package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Mode     string         `yaml:"mode"`
	Database DatabaseConfig `yaml:"database"`
	Server   ServerConfig   `yaml:"server"`
	RSS      RSSConfig      `yaml:"rss"`
	Stocks   StockConfig    `yaml:"stocks"`
	Feeds    []FeedConfig   `yaml:"feeds"`
	OpenAPI  OpenAPIConfig  `yaml:"openapi"`
	Proxy    ProxyConfig    `yaml:"proxy"`
}

type DatabaseConfig struct {
	Driver string `yaml:"driver"`
	DSN    string `yaml:"dsn"`
}
type ServerConfig struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
}

// 每个代理在配置中直接提供密钥，身份与权限由服务器配置决定。
type ProxyCredential struct {
	ID    string `yaml:"id"`
	Token string `yaml:"token"`
}
type OpenAPIConfig struct {
	Proxies []ProxyCredential `yaml:"proxies"`
}
type ProxyConfig struct {
	ServerURL   string `yaml:"server_url"`
	ID          string `yaml:"id"`
	Token       string `yaml:"token"`
	Concurrency int    `yaml:"concurrency"`
	StateDir    string `yaml:"state_dir"`
	MaxCacheMB  int    `yaml:"max_cache_mb"`
}

type RSSConfig struct {
	FetchIntervalMinutes int    `yaml:"fetch_interval_minutes"`
	ImageWidth           int    `yaml:"image_width"`
	ImageHeight          int    `yaml:"image_height"`
	MaxAgeHours          int    `yaml:"max_age_hours"`
	ImageResizeFilter    string `yaml:"image_resize_filter"`
}

func (c *RSSConfig) MaxAgeDuration() time.Duration {
	if c.MaxAgeHours <= 0 {
		return 72 * time.Hour
	}
	return time.Duration(c.MaxAgeHours) * time.Hour
}
func (c *RSSConfig) UseCatmullRom() bool { return strings.ToLower(c.ImageResizeFilter) != "nearest" }

// 行情仍由服务器获取并通过内存快照供设备轮播。
type StockConfig struct {
	Enabled        bool          `yaml:"enabled"`
	RefreshSeconds int           `yaml:"refresh_seconds"`
	Symbols        []StockSymbol `yaml:"symbols"`
}
type StockSymbol struct {
	Code string `yaml:"code"`
	Name string `yaml:"name"`
}
type FeedConfig struct {
	Name    string `yaml:"name"`
	URL     string `yaml:"url"`
	Enabled bool   `yaml:"enabled"`
}

var AppConfig *Config

func MaxAge() time.Duration {
	if AppConfig == nil {
		return 72 * time.Hour
	}
	return AppConfig.RSS.MaxAgeDuration()
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := Config{
		Mode:     "server",
		Database: DatabaseConfig{Driver: "sqlite", DSN: "data/rss.db"},
		Server:   ServerConfig{Host: "0.0.0.0", Port: 8080},
		RSS:      RSSConfig{FetchIntervalMinutes: 15, ImageWidth: 320, ImageHeight: 240, MaxAgeHours: 72, ImageResizeFilter: "catmullrom"},
		Proxy:    ProxyConfig{Concurrency: 4, StateDir: "data/proxy", MaxCacheMB: 128},
	}
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	if cfg.Mode != "server" && cfg.Mode != "proxy" {
		return nil, fmt.Errorf("mode 必须为 server 或 proxy")
	}
	if cfg.RSS.FetchIntervalMinutes < 1 || cfg.RSS.FetchIntervalMinutes > 10080 {
		return nil, fmt.Errorf("rss.fetch_interval_minutes 必须为 1~10080")
	}
	if cfg.RSS.MaxAgeHours < 1 || cfg.RSS.MaxAgeHours > 87600 {
		return nil, fmt.Errorf("rss.max_age_hours 必须为 1~87600")
	}
	if cfg.RSS.ImageWidth < 1 || cfg.RSS.ImageWidth > 1920 || cfg.RSS.ImageHeight < 1 || cfg.RSS.ImageHeight > 1920 {
		return nil, fmt.Errorf("RSS 图片宽高必须为 1~1920")
	}
	if cfg.RSS.ImageResizeFilter != "catmullrom" && cfg.RSS.ImageResizeFilter != "nearest" {
		return nil, fmt.Errorf("image_resize_filter 必须为 catmullrom 或 nearest")
	}
	if cfg.Proxy.Concurrency < 1 || cfg.Proxy.Concurrency > 32 {
		return nil, fmt.Errorf("proxy.concurrency 必须为 1~32")
	}
	if cfg.Proxy.MaxCacheMB < 1 || cfg.Proxy.MaxCacheMB > 10240 {
		return nil, fmt.Errorf("proxy.max_cache_mb 必须为 1~10240")
	}
	AppConfig = &cfg
	return &cfg, nil
}
