package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
)

const testToken = "test-proxy-secret"

func testService(t *testing.T, previewTimeout time.Duration, extra ...config.ProxyCredential) (*Service, *httptest.Server, *gorm.DB) {
	t.Helper()
	cfg := &config.Config{Mode: "server", Database: config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "rss.db")}, RSS: config.RSSConfig{FetchIntervalMinutes: 15, ImageWidth: 320, ImageHeight: 240, MaxAgeHours: 72}, OpenAPI: config.OpenAPIConfig{Proxies: []config.ProxyCredential{{ID: "test-proxy", Token: testToken}}}}
	cfg.OpenAPI.Proxies = append(cfg.OpenAPI.Proxies, extra...)
	if err := database.Init(&cfg.Database); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	s, err := New(db, cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if previewTimeout > 0 {
		s.previewTimeout = previewTimeout
	}
	mux := http.NewServeMux()
	s.Mount(mux)
	srv := httptest.NewServer(mux)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done; srv.Close(); sqlDB, _ := db.DB(); sqlDB.Close() })
	return s, srv, db
}

func dialProxy(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	return dialProxyAs(t, srv, "test-proxy", testToken, 2)
}

func dialProxyAs(t *testing.T, srv *httptest.Server, id, token string, capacity int, caps ...string) *websocket.Conn {
	t.Helper()
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/openapi/v1/proxy/ws", header)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.WriteJSON(protocol.Message{Version: protocol.Version, Type: "hello", ProxyID: id, Capacity: capacity, Capabilities: caps}); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var welcome protocol.Message
	if err := c.ReadJSON(&welcome); err != nil || welcome.Type != "welcome" {
		t.Fatalf("握手失败: %+v %v", welcome, err)
	}
	return c
}

func readTask(t *testing.T, c *websocket.Conn) *protocol.Task {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var m protocol.Message
		if err := c.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		if m.Type == "task" && m.Task != nil {
			return m.Task
		}
	}
}

func sendResult(t *testing.T, c *websocket.Conn, result protocol.Result) protocol.Ack {
	t.Helper()
	if err := c.WriteJSON(protocol.Message{Version: protocol.Version, Type: "result", Result: &result}); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var m protocol.Message
		if err := c.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		if m.Ack != nil {
			return *m.Ack
		}
	}
}

func request(t *testing.T, srv *httptest.Server, path, method string, body []byte, headers map[string]string) (int, []byte) {
	t.Helper()
	r, err := http.NewRequest(method, srv.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}

func TestProxyIngestionAndDurableAcknowledgement(t *testing.T) {
	s, srv, db := testService(t, 0)
	var upstream atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.Add(1)
		http.Error(w, "服务器不应访问这里", 500)
	}))
	defer source.Close()
	feed := models.Feed{Name: "remote", URL: source.URL, Enabled: true}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	s.Notify()
	c := dialProxy(t, srv)
	task := readTask(t, c)
	if task.Kind != "fetch" || task.FeedID != feed.ID {
		t.Fatalf("任务不符: %+v", task)
	}
	var jpegData bytes.Buffer
	jpeg.Encode(&jpegData, image.NewRGBA(image.Rect(0, 0, 320, 240)), nil)
	code, data := request(t, srv, "/openapi/v1/assets", "POST", jpegData.Bytes(), map[string]string{"X-Task-ID": task.ID, "X-Task-Lease": task.Lease})
	if code != 200 {
		t.Fatalf("上传失败 %d %s", code, data)
	}
	var asset protocol.AssetReply
	if err := json.Unmarshal(data, &asset); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	result := protocol.Result{ID: newID(), TaskID: task.ID, Lease: task.Lease, ETag: "test-etag", Items: []protocol.Item{{Title: "代理采集", URL: source.URL + "/item", PublishedAt: &now, Asset: asset.Asset}}}
	ack := sendResult(t, c, result)
	if !ack.Accepted {
		t.Fatalf("入库失败 %+v", ack)
	}
	encoded, _ := json.Marshal(result)
	code, data = request(t, srv, "/openapi/v1/results", "POST", encoded, nil)
	if code != 200 {
		t.Fatalf("重复上报未确认 %d %s", code, data)
	}
	var items []models.Item
	if err := db.Find(&items).Error; err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ImagePath == "" {
		t.Fatalf("重复条目或缺少图片: %+v", items)
	}
	if _, err := os.Stat(filepath.Join(s.imageDir, items[0].ImagePath)); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&feed, feed.ID).Error; err != nil {
		t.Fatal(err)
	}
	if feed.ETag != "test-etag" || feed.LastProxyID != "test-proxy" || feed.LastSuccessAt == nil {
		t.Fatalf("健康状态未提交: %+v", feed)
	}
	// 新服务实例从数据库恢复幂等确认，不依赖旧进程内存。
	restarted, err := New(db, s.cfg, s.imageDir)
	if err != nil {
		t.Fatal(err)
	}
	if ack := restarted.acceptResult("test-proxy", result); !ack.Accepted {
		t.Fatalf("重启后未确认 %+v", ack)
	}
	result.Items[0].Title = "篡改已确认结果"
	if ack := s.acceptResult("test-proxy", result); ack.Accepted || !ack.Terminal {
		t.Fatalf("冲突重放应拒绝 %+v", ack)
	}
	if upstream.Load() != 0 {
		t.Fatalf("server 发出了 %d 次源站请求", upstream.Load())
	}
}

func TestProxyIngestionStripsURLFragments(t *testing.T) {
	s, srv, db := testService(t, 0)
	feed := models.Feed{Name: "remote", URL: "https://example.com/rss", Enabled: true}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	known := models.Item{FeedID: feed.ID, Title: "已入库", URL: "https://example.com/known"}
	if err := db.Create(&known).Error; err != nil {
		t.Fatal(err)
	}
	s.Notify()
	c := dialProxy(t, srv)
	task := readTask(t, c)
	result := protocol.Result{ID: newID(), TaskID: task.ID, Lease: task.Lease, Items: []protocol.Item{
		{Title: "已有条目的新锚点", URL: known.URL + "#section"},
		{Title: "帖子", URL: "https://www.v2ex.com/t/1261435#reply56"},
		{Title: "同帖新回复", URL: "https://www.v2ex.com/t/1261435#reply60"},
		{Title: "同帖无锚点", URL: "https://www.v2ex.com/t/1261435"},
		{Title: "其他源", URL: "https://example.com/article?ref=%23value#intro"},
		{Title: "其他源另一锚点", URL: "https://example.com/article?ref=%23value#details"},
		{Title: "不同查询参数", URL: "https://example.com/article?ref=other#"},
	}}
	if ack := sendResult(t, c, result); !ack.Accepted {
		t.Fatalf("入库失败 %+v", ack)
	}
	// 清洗只作用于入库副本，原始结果重放仍应通过幂等确认。
	if ack := sendResult(t, c, result); !ack.Accepted {
		t.Fatalf("重复上报未确认 %+v", ack)
	}
	var items []models.Item
	if err := db.Where("feed_id = ?", feed.ID).Order("id").Find(&items).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{
		known.URL,
		"https://www.v2ex.com/t/1261435",
		"https://example.com/article?ref=%23value",
		"https://example.com/article?ref=other",
	}
	if len(items) != len(want) {
		t.Fatalf("去锚点后应保留 %d 条，实际 %+v", len(want), items)
	}
	for i, item := range items {
		if item.URL != want[i] {
			t.Fatalf("条目 URL 不符：got %q, want %q", item.URL, want[i])
		}
	}
}

func TestProxyAuthenticationAndFeedListing(t *testing.T) {
	_, srv, db := testService(t, 0)
	resp, err := http.Get(srv.URL + "/openapi/v1/feeds")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("无凭证状态 %d", resp.StatusCode)
	}
	db.Create(&models.Feed{Name: "disabled", URL: "https://example.com/rss", Enabled: false})
	code, data := request(t, srv, "/openapi/v1/feeds?enabled=false", "GET", nil, nil)
	if code != 200 || !bytes.Contains(data, []byte("disabled")) {
		t.Fatalf("列表失败 %d %s", code, data)
	}
	code, _ = request(t, srv, "/openapi/v1/feeds?limit=9999", "GET", nil, nil)
	if code != 400 {
		t.Fatalf("分页限制 %d", code)
	}
}

func TestStaleTasksCannotWrite(t *testing.T) {
	for _, change := range []string{"version", "disabled", "deleted", "lease", "expired"} {
		t.Run(change, func(t *testing.T) {
			s, srv, db := testService(t, 0)
			feed := models.Feed{Name: "remote", URL: "https://example.com/rss", Enabled: true}
			db.Create(&feed)
			s.Notify()
			c := dialProxy(t, srv)
			task := readTask(t, c)
			s.mu.Lock()
			switch change {
			case "version":
				db.Model(&feed).Update("version", gorm.Expr("version + 1"))
			case "disabled":
				db.Model(&feed).Update("enabled", false)
			case "deleted":
				db.Delete(&feed)
			case "lease":
				task.Lease = "wrong-lease"
			case "expired":
				db.Model(&models.FetchJob{}).Where("id = ?", task.ID).Update("deadline", time.Now().Add(-time.Second))
			}
			s.mu.Unlock()
			result := protocol.Result{ID: newID(), TaskID: task.ID, Lease: task.Lease, Items: []protocol.Item{{Title: "旧结果", URL: "https://example.com/item"}}}
			ack := s.acceptResult("test-proxy", result)
			if ack.Accepted || !ack.Terminal {
				t.Fatalf("旧任务未拒绝 %+v", ack)
			}
			var count int64
			db.Model(&models.Item{}).Count(&count)
			if count != 0 {
				t.Fatalf("旧任务插入了 %d 条", count)
			}
		})
	}
}

func TestRemotePreviewAndUnavailableProxy(t *testing.T) {
	s, srv, _ := testService(t, 0)
	if _, err := s.Preview(context.Background(), "https://example.com/rss"); err == nil {
		t.Fatal("无代理仍成功")
	} else if e, ok := err.(*protocol.Error); !ok || e.Status != 503 {
		t.Fatalf("错误类型 %v", err)
	}
	c := dialProxy(t, srv)
	done := make(chan error, 1)
	go func() {
		p, err := s.Preview(context.Background(), "https://example.com/rss")
		if err == nil && (p == nil || p.Title != "远程预览") {
			done <- protocol.NewError(500, "预览不符")
			return
		}
		done <- err
	}()
	task := readTask(t, c)
	if task.Kind != "preview" || task.FeedID != 0 {
		t.Fatalf("预览任务不符 %+v", task)
	}
	ack := sendResult(t, c, protocol.Result{ID: newID(), TaskID: task.ID, Lease: task.Lease, Preview: &protocol.Preview{URL: task.URL, Title: "远程预览", Items: []protocol.PreviewItem{}}})
	if !ack.Accepted {
		t.Fatalf("预览被拒 %+v", ack)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPreviewTimeoutCancelsTask(t *testing.T) {
	s, srv, db := testService(t, 80*time.Millisecond)
	c := dialProxy(t, srv)
	done := make(chan error, 1)
	go func() { _, err := s.Preview(context.Background(), "https://example.com/rss"); done <- err }()
	task := readTask(t, c)
	err := <-done
	if e, ok := err.(*protocol.Error); !ok || e.Status != 504 {
		t.Fatalf("超时错误不符 %v", err)
	}
	var job models.FetchJob
	db.First(&job, "id = ?", task.ID)
	if job.State != "cancelled" {
		t.Fatalf("预览未取消 %s", job.State)
	}
}

func TestUnreferencedStagingSurvivesCleanup(t *testing.T) {
	s, _, _ := testService(t, 0)
	path := filepath.Join(s.imageDir, ".incoming", "task", "lease", "image.jpg")
	os.MkdirAll(filepath.Dir(path), 0755)
	os.WriteFile(path, []byte("staged"), 0644)
	s.maintain()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("清理误删在途图片 %v", err)
	}
}
