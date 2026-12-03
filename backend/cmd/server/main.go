package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/esp32-rss-display/backend/internal/buildinfo"
	"github.com/esp32-rss-display/backend/internal/proxy"
	"github.com/esp32-rss-display/backend/server/admin"
	"github.com/esp32-rss-display/backend/server/api"
	"github.com/esp32-rss-display/backend/server/collector"
	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/image"
	"github.com/esp32-rss-display/backend/server/interest"
	"github.com/esp32-rss-display/backend/server/models"
	"github.com/esp32-rss-display/backend/server/stocks"
	"github.com/esp32-rss-display/backend/server/translate"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	"gorm.io/gorm"
)

var configPath string
var imageDir string
var rootCmd = &cobra.Command{Use: "server", RunE: run}

func init() {
	rootCmd.Version = buildinfo.Current().String()
	rootCmd.SetVersionTemplate("{{.Version}}\n")
	rootCmd.Flags().StringVar(&configPath, "config", "config.yaml", "Path to config file")
	rootCmd.Flags().StringVar(&imageDir, "image-dir", "data/images", "Path to image directory")
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		log.Fatal(err)
	}
}

func run(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}
	log.Printf("启动 %s: %s", cfg.Mode, buildinfo.Current())
	ctx, cancel := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if cfg.Mode == "proxy" {
		err := proxy.Run(ctx, &cfg.Proxy)
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return nil
		}
		return err
	}
	return runServer(ctx, cfg)
}

func runServer(ctx context.Context, cfg *config.Config) error {
	if err := os.MkdirAll(imageDir, 0755); err != nil {
		return err
	}
	if err := database.Init(&cfg.Database); err != nil {
		return err
	}
	db := database.GetDB()
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	svc, err := collector.New(db, cfg, imageDir)
	if err != nil {
		return err
	}
	api.SetImageDir(imageDir)
	api.SetCollector(svc)
	defer api.SetCollector(nil)
	initFeeds(cfg.Feeds)

	// 翻译和兴趣评分在入库事务提交后唤醒，不阻塞采集确认。
	workerCtx, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	interestCfg := cfg.Interest.WithDefaults()
	apiKey := strings.TrimSpace(interestCfg.APIKey)
	interestClient := interest.NewClient(apiKey, interestCfg.Model, time.Duration(interestCfg.TimeoutSeconds)*time.Second)
	interestService := interest.NewService(db, interestCfg, cfg.RSS.MaxAgeDuration(), interestClient.Score, apiKey != "")
	api.SetInterestService(interestService)
	defer api.SetInterestService(nil)
	interestDone := make(chan struct{})
	go func() { defer close(interestDone); interestService.Run(workerCtx) }()
	defer func() { stopWorker(); <-interestDone }()
	// 翻译请求经采集代理执行：服务器只维护待译队列，不直接访问翻译接口。
	translationService := translate.NewService(db, svc.Translate, cfg.RSS.MaxAgeDuration())
	svc.SetAfterIngest(func() { translationService.Notify(); interestService.Notify() })
	translationDone := make(chan struct{})
	go func() {
		defer close(translationDone)
		translationService.Run(workerCtx)
	}()
	defer func() { stopWorker(); <-translationDone }()

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("GET /v1/device/{device_id}/next", api.GetNextItem)
	mux.HandleFunc("POST /v1/item/{item_id}/rating", api.RateItem)
	mux.HandleFunc("GET /v1/feeds", api.ListFeeds)
	mux.HandleFunc("POST /v1/feeds", api.CreateFeed)
	mux.HandleFunc("PATCH /v1/feeds/{id}", api.UpdateFeed)
	mux.HandleFunc("DELETE /v1/feeds/{id}", api.DeleteFeed)
	mux.HandleFunc("POST /v1/feeds/{id}/cover", api.UploadFeedCover)
	mux.HandleFunc("DELETE /v1/feeds/{id}/cover", api.DeleteFeedCover)
	mux.HandleFunc("GET /admin/status", api.AdminStatusHandler)
	mux.HandleFunc("GET /admin/feeds/{id}/items", api.AdminFeedItems)
	mux.HandleFunc("POST /admin/feeds/preview", api.AdminPreviewFeed)
	mux.HandleFunc("POST /admin/feeds/{id}/refresh", api.AdminRefreshFeed)
	mux.HandleFunc("GET /admin/proxies", api.AdminProxies)
	mux.HandleFunc("GET /admin/config", api.GetAdminConfig)
	mux.HandleFunc("PUT /admin/config", api.PutAdminConfig(translationService.ConfigChanged))
	mux.HandleFunc("GET /admin/translation/status", api.GetTranslationStatus(translationService))
	mux.HandleFunc("POST /admin/translation/retry", api.RetryTranslation(translationService))
	mux.HandleFunc("GET /admin/interest/status", api.GetInterestStatus)
	mux.HandleFunc("POST /admin/interest/retry", api.RetryInterest)
	mux.HandleFunc("POST /admin/interest/rescore", api.RescoreInterest)
	mux.HandleFunc("GET /nfc/{device_id}", api.NFCRedirect)
	svc.Mount(mux)
	admin.Mount(mux)
	image.Mount(mux, imageDir)
	done := make(chan struct{})
	go func() { defer close(done); svc.Run(workerCtx) }()
	defer func() { stopWorker(); <-done }()
	stockService := stocks.New(&cfg.Stocks)
	if stockService != nil {
		stockService.Start()
		api.StockQuotes = stockService
		defer func() { stockService.Stop(); api.StockQuotes = nil }()
	}
	addr := net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port))
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer server.Close()
	log.Printf("server 启动于 %s，RSS 全部由 proxy 执行，已配置代理 %d 个", addr, len(cfg.OpenAPI.Proxies))
	errorsCh := make(chan error, 1)
	go func() { errorsCh <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
	case err := <-errorsCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	stopWorker()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		server.Close()
		return err
	}
	log.Println("server 已停止")
	return nil
}

// 配置文件仅作为首次种子，不覆盖管理页保存的名称和启停状态。
func initFeeds(feeds []config.FeedConfig) {
	db := database.GetDB()
	for _, f := range feeds {
		var existing models.Feed
		if err := db.Where("url = ?", f.URL).First(&existing).Error; err == nil {
			continue
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("查询订阅源失败: %v", err)
			continue
		}
		feed := models.Feed{Name: f.Name, URL: f.URL, Enabled: f.Enabled, Version: 1, InterestFilterEnabled: f.InterestFilterEnabled}
		if err := db.Transaction(func(tx *gorm.DB) error {
			if feed.InterestFilterEnabled {
				settings, err := database.LockSettings(tx)
				if err != nil {
					return err
				}
				if settings.InterestPreferences == "" {
					return fmt.Errorf("开启兴趣过滤前须在管理页保存兴趣偏好")
				}
				if config.AppConfig == nil || strings.TrimSpace(config.AppConfig.Interest.APIKey) == "" {
					return fmt.Errorf("开启兴趣过滤前须配置 OpenRouter API Key")
				}
			}
			return tx.Create(&feed).Error
		}); err != nil {
			log.Printf("创建订阅源 %s 失败: %v", f.Name, err)
		}
	}
}
