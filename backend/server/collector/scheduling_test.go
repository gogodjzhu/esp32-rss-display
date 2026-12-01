package collector

import (
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/models"
)

func TestMultipleProxiesUseExclusiveLeases(t *testing.T) {
	s, srv, db := testService(t, 0, config.ProxyCredential{ID: "other-proxy", Token: "different-proxy-secret"})
	first := dialProxyAs(t, srv, "test-proxy", testToken, 1)
	second := dialProxyAs(t, srv, "other-proxy", "different-proxy-secret", 1)
	for _, name := range []string{"one", "two"} {
		if err := db.Create(&models.Feed{Name: name, URL: "https://example.com/" + name, Enabled: true}).Error; err != nil {
			t.Fatal(err)
		}
	}
	s.Notify()
	a, b := readTask(t, first), readTask(t, second)
	if a.FeedID == b.FeedID || a.ID == b.ID {
		t.Fatalf("同一源分配到两个节点: %+v %+v", a, b)
	}
	if ack := s.acceptResult("other-proxy", protocol.Result{ID: newID(), TaskID: a.ID, Lease: a.Lease}); ack.Accepted || !ack.Terminal {
		t.Fatalf("跨身份上报未拒绝 %+v", ack)
	}
	// 即使凭证已失效，旧节点的结果也不能抢在新任务之前入库。
	s.mu.Lock()
	db.Model(&models.FetchJob{}).Where("id = ?", a.ID).Update("heartbeat_at", time.Now().Add(-2*time.Minute))
	s.mu.Unlock()
	if err := s.step(); err != nil {
		t.Fatal(err)
	}
	if ack := s.acceptResult("test-proxy", protocol.Result{ID: newID(), TaskID: a.ID, Lease: a.Lease}); ack.Accepted || !ack.Terminal {
		t.Fatalf("旧租约未拒绝 %+v", ack)
	}
	var count int64
	if err := db.Model(&models.FetchJob{}).Where("feed_id = ? AND state IN ?", a.FeedID, []string{"pending", "running"}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("租约回收后应保留一个有效任务，实际 %d", count)
	}
}
