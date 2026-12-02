package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
	if cfg.Interest.Model != "~typesafe/jev-latest" || cfg.Interest.APIKey != "" || cfg.Interest.TimeoutSeconds != 30 || cfg.Interest.Concurrency != 2 {
		t.Fatalf("兴趣配置默认值不符：%+v", cfg.Interest)
	}
	cfg, err = loadTestConfig(t, "mode: proxy\nproxy:\n  server_url: https://example.com\n  id: proxy-01\n  token: test-config-token\n")
	if err != nil || cfg.Mode != "proxy" || cfg.Proxy.Token != "test-config-token" || cfg.Proxy.Concurrency != 4 || cfg.Proxy.MaxCacheMB != 128 {
		t.Fatalf("代理配置不符 %+v %v", cfg, err)
	}
}

func TestInterestAPIKeyFromConfig(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "environment-key-must-not-be-used")
	cfg, err := loadTestConfig(t, "interest:\n  api_key: 'test-config-secret'\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Interest.APIKey != "test-config-secret" {
		t.Fatal("未从 api_key 读取密钥")
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "test-config-secret") {
		t.Fatal("JSON 序列化泄露密钥")
	}
	cfg, err = loadTestConfig(t, "interest:\n  api_key: ''\n")
	if err != nil || cfg.Interest.APIKey != "" {
		t.Fatal("空密钥应允许启动且不回退环境变量")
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
		"interest:\n  timeout_seconds: 0\n",
		"interest:\n  timeout_seconds: 121\n",
		"interest:\n  concurrency: 0\n",
		"interest:\n  concurrency: 9\n",
		"interest:\n  model: ''\n",
		"interest:\n  api_key_env: OPENROUTER_API_KEY\n",
	} {
		t.Run(body, func(t *testing.T) {
			if _, err := loadTestConfig(t, body); err == nil {
				t.Fatalf("非法配置未拒绝 %q", body)
			}
		})
	}
}
