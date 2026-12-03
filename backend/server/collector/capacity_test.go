package collector

import (
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/fetcher"
	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/models"
)

// 所有正式代理注册全部处理器；某节点满载时，所有任务类型仍能使用另一空闲节点。
func TestAllTaskKindsShareProxyCapacity(t *testing.T) {
	s, srv, db := testService(t, 0, config.ProxyCredential{ID: "second-proxy", Token: "second-token"})
	kinds := fetcher.Kinds()
	dialProxyAs(t, srv, "test-proxy", testToken, 1, kinds...)
	dialProxyAs(t, srv, "second-proxy", "second-token", 1, kinds...)
	s.mu.Lock()
	defer s.mu.Unlock()
	deadline := time.Now().Add(time.Minute)
	if err := db.Create(&models.FetchJob{ID: "first-busy", Kind: "fetch", State: "running", ProxyID: "test-proxy", Deadline: &deadline}).Error; err != nil {
		t.Fatal(err)
	}
	for kind := range kindHandlers {
		if !fetcher.Supported(kind) {
			t.Fatalf("正式代理遗漏任务处理器: %s", kind)
		}
		n, err := s.availableNode(kind)
		if err != nil || n == nil || n.id != "second-proxy" {
			t.Fatalf("任务 %s 未选中空闲的全能力代理: node=%+v err=%v", kind, n, err)
		}
	}
	if err := db.Create(&models.FetchJob{ID: "second-busy", Kind: "translate", State: "running", ProxyID: "second-proxy", Deadline: &deadline}).Error; err != nil {
		t.Fatal(err)
	}
	for kind := range kindHandlers {
		n, err := s.availableNode(kind)
		if err != nil || n != nil {
			t.Fatalf("所有节点满载时任务 %s 仍获得节点: %+v err=%v", kind, n, err)
		}
	}
}
