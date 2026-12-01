package collector

import (
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/proxy"
	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
)

func startRealProxy(t *testing.T, serverURL string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	cfg := &config.ProxyConfig{ServerURL: serverURL, ID: "test-proxy", Token: testToken, Concurrency: 2, StateDir: t.TempDir(), MaxCacheMB: 16}
	go func() { done <- proxy.Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("代理退出超时")
		}
	})
}

func waitCollected(t *testing.T, db *gorm.DB, feedID uint, timeout time.Duration) models.Item {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		var item models.Item
		res := db.Where("feed_id = ?", feedID).Limit(1).Find(&item)
		if res.Error != nil {
			t.Fatal(res.Error)
		}
		if res.RowsAffected > 0 {
			return item
		}
		select {
		case <-tick.C:
		case <-timer.C:
			t.Fatal("代理结果未能恢复入库")
		}
	}
}

func TestInflightFetchSurvivesWebSocketDisconnect(t *testing.T) {
	s, srv, db := testService(t, 0)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var cancelled atomic.Bool
	var calls atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rss" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			cancelled.Store(true)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<rss version="2.0"><channel><title>断线测试</title><link>http://`+r.Host+`</link><item><title>在途新闻</title><link>http://`+r.Host+`/article</link></item></channel></rss>`)
	}))
	defer source.Close()
	feed := models.Feed{Name: "disconnect", URL: source.URL + "/rss", Enabled: true}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	s.Notify()
	startRealProxy(t, srv.URL)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("代理未开始抓取")
	}
	s.mu.Lock()
	s.nodes["test-proxy"].session.conn.Close()
	s.mu.Unlock()
	select {
	case <-time.After(150 * time.Millisecond):
	}
	if cancelled.Load() {
		t.Fatal("WebSocket 断开取消了独立的 RSS 请求")
	}
	close(release)
	item := waitCollected(t, db, feed.ID, 5*time.Second)
	if item.Title != "在途新闻" || calls.Load() != 1 {
		t.Fatalf("在途结果未恢复或重复抓取: %+v calls=%d", item, calls.Load())
	}
}

func TestFailedAssetUploadRetriesOnHealthyConnection(t *testing.T) {
	s, srv, db := testService(t, 0)
	base, _ := url.Parse(srv.URL)
	forward := httputil.NewSingleHostReverseProxy(base)
	var uploads atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/openapi/v1/assets" && uploads.Add(1) == 1 {
			http.Error(w, "临时存储失败", 503)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	defer front.Close()
	var sourceCalls atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/image.png" {
			w.Header().Set("Content-Type", "image/png")
			png.Encode(w, image.NewRGBA(image.Rect(0, 0, 320, 240)))
			return
		}
		sourceCalls.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<rss version="2.0"><channel><title>上传重试</title><link>http://`+r.Host+`</link><item><title>带图新闻</title><link>http://`+r.Host+`/article</link><description><![CDATA[<img src="http://`+r.Host+`/image.png">]]></description></item></channel></rss>`)
	}))
	defer source.Close()
	feed := models.Feed{Name: "upload-retry", URL: source.URL + "/rss", Enabled: true}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	s.Notify()
	startRealProxy(t, front.URL)
	item := waitCollected(t, db, feed.ID, 8*time.Second)
	if item.ImagePath == "" || uploads.Load() < 2 || sourceCalls.Load() != 1 {
		t.Fatalf("上传未独立重试: %+v uploads=%d feeds=%d", item, uploads.Load(), sourceCalls.Load())
	}
}
