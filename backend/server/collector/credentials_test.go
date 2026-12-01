package collector

import (
	"testing"

	"github.com/esp32-rss-display/backend/server/config"
)

func TestDirectTokenCredentials(t *testing.T) {
	for _, token := range []string{"", "   "} {
		cfg := &config.Config{OpenAPI: config.OpenAPIConfig{Proxies: []config.ProxyCredential{{ID: "proxy-01", Token: token}}}}
		if _, err := New(nil, cfg, t.TempDir()); err == nil {
			t.Fatal("空 token 未被拒绝")
		}
	}
	cfg := &config.Config{OpenAPI: config.OpenAPIConfig{Proxies: []config.ProxyCredential{{ID: "proxy-01", Token: "direct-test-token"}}}}
	service, err := New(nil, cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(service.credentials) != 1 {
		t.Fatal("明文 token 未登记")
	}
	cfg.OpenAPI.Proxies = append(cfg.OpenAPI.Proxies, config.ProxyCredential{ID: "proxy-02", Token: "direct-test-token"})
	if _, err := New(nil, cfg, t.TempDir()); err == nil {
		t.Fatal("不同代理共用 token 未被拒绝")
	}
}
