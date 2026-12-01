package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadTestConfig(t *testing.T, body string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	previous := AppConfig
	t.Cleanup(func() { AppConfig = previous })
	return Load(path)
}

func TestModesAndDefaults(t *testing.T) {
	cfg, err := loadTestConfig(t, "{}")
	if err != nil || cfg.Mode != "server" || cfg.RSS.FetchIntervalMinutes != 15 {
		t.Fatalf("默认值不符 %+v %v", cfg, err)
	}
	cfg, err = loadTestConfig(t, "mode: proxy\nproxy:\n  server_url: https://example.com\n  id: proxy-01\n  token: test-config-token\n")
	if err != nil || cfg.Mode != "proxy" || cfg.Proxy.Token != "test-config-token" || cfg.Proxy.Concurrency != 4 || cfg.Proxy.MaxCacheMB != 128 {
		t.Fatalf("代理配置不符 %+v %v", cfg, err)
	}
}

func TestRejectInvalidAndRemovedOptions(t *testing.T) {
	for _, body := range []string{
		"mode: mixed\n",
		"rss:\n  fetch_interval_minutes: 0\n",
		"rss:\n  image_width: 999999\n",
		"rss:\n  local_fetch_enabled: true\n",
		"proxy:\n  concurrency: 33\n",
		"proxy:\n  max_cache_mb: 0\n",
	} {
		t.Run(body, func(t *testing.T) {
			if _, err := loadTestConfig(t, body); err == nil {
				t.Fatalf("非法配置未拒绝 %q", body)
			}
		})
	}
}
