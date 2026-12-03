package collector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/api"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
	"github.com/esp32-rss-display/backend/server/translate"
)

// 代理采集与旧分支翻译入口合并后，新条目提交应立即唤醒翻译，且不阻塞确认。
func TestProxyIngestNotifiesTranslationAfterCommit(t *testing.T) {
	s, srv, db := testService(t, 0)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	translation := translate.NewService(db, func(ctx context.Context, items []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
		}
		out := make([]protocol.TranslateItemResult, 0, len(items))
		for _, it := range items {
			out = append(out, protocol.TranslateItemResult{ItemID: it.ItemID, Text: "代理新闻译文"})
		}
		return out, nil
	}, 72*time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); translation.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	var notifications atomic.Int32
	s.SetAfterIngest(func() {
		// 回调应已释放调度锁，并且能读到事务提交后的数据。
		s.Snapshot()
		var count int64
		if err := db.Model(&models.Item{}).Count(&count).Error; err != nil || count != 1 {
			t.Errorf("通知先于入库提交: count=%d err=%v", count, err)
		}
		notifications.Add(1)
		translation.Notify()
	})
	feed := models.Feed{Name: "translation-merge", URL: "https://example.com/merge/rss", Enabled: true}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	s.Notify()
	conn := dialProxy(t, srv)
	task := readTask(t, conn)
	result := protocol.Result{ID: newID(), TaskID: task.ID, Lease: task.Lease, Items: []protocol.Item{{Title: "Proxy news title", URL: "https://example.com/merge/item"}}}
	if ack := sendResult(t, conn, result); !ack.Accepted {
		t.Fatalf("翻译未结束时入库应已确认: %+v", ack)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("新条目未触发后台翻译")
	}
	if ack := sendResult(t, conn, result); !ack.Accepted {
		t.Fatalf("重复确认失败: %+v", ack)
	}
	if notifications.Load() != 1 {
		t.Fatalf("重复结果唤醒了翻译: %d", notifications.Load())
	}
	close(release)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	var item models.Item
	for {
		var current models.Item
		if err := db.Where("feed_id = ?", feed.ID).First(&current).Error; err != nil {
			t.Fatal(err)
		}
		if current.TranslatedTitle != "" {
			item = current
			break
		}
		select {
		case <-tick.C:
		case <-timer.C:
			t.Fatal("译文未保存")
		}
	}
	for _, enabled := range []bool{true, false} {
		if _, err := database.SaveSettings(db, enabled); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/v1/device/merge-translation/next", nil)
		req.SetPathValue("device_id", "merge-translation")
		rec := httptest.NewRecorder()
		api.GetNextItem(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("next: %d %s", rec.Code, rec.Body.String())
		}
		var response api.NextItemResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		want := item.Title
		if enabled {
			want = item.TranslatedTitle
		}
		if response.ItemID != item.ID || response.Title != want {
			t.Fatalf("开关与设备标题不符: %+v want=%s", response, want)
		}
	}
}
