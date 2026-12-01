package collector

import (
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/proxy"
	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/models"
)

// 使用真实代理客户端贯通出站连接、RSS/图片抓取、上传、入库与远程预览。
func TestEndToEndProxyCollection(t *testing.T) {
	s, srv, db := testService(t, 0)
	var rssRequests, imageRequests atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rss":
			rssRequests.Add(1)
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, `<rss version="2.0"><channel><title>代理端到端</title><link>https://example.com</link><item><title>带图新闻</title><link>https://example.com/item</link><description><![CDATA[<img src="http://`+r.Host+`/image.png">]]></description></item></channel></rss>`)
		case "/image.png":
			imageRequests.Add(1)
			w.Header().Set("Content-Type", "image/png")
			png.Encode(w, image.NewRGBA(image.Rect(0, 0, 640, 480)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer source.Close()
	feed := models.Feed{Name: "e2e", URL: source.URL + "/rss", Enabled: true}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	s.Notify()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- proxy.Run(ctx, &config.ProxyConfig{ServerURL: srv.URL, ID: "test-proxy", Token: testToken, Concurrency: 2, StateDir: t.TempDir(), MaxCacheMB: 16})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && ctx.Err() == nil {
				t.Errorf("proxy: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("proxy 未能停止")
		}
	})
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	var item models.Item
	for {
		if err := db.Where("feed_id = ?", feed.ID).First(&item).Error; err == nil && item.ImagePath != "" {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("真实 proxy 未完成条目及图片入库")
		}
	}
	if _, err := os.Stat(filepath.Join(s.imageDir, item.ImagePath)); err != nil {
		t.Fatal(err)
	}
	previewCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	p, err := s.Preview(previewCtx, source.URL+"/rss")
	if err != nil || p.Title != "代理端到端" || len(p.Items) != 1 {
		t.Fatalf("远程预览: %+v %v", p, err)
	}
	if rssRequests.Load() < 2 || imageRequests.Load() != 1 {
		t.Fatalf("上游请求不符 RSS=%d image=%d", rssRequests.Load(), imageRequests.Load())
	}
}
