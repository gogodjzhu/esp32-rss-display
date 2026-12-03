// Package translate 维护待翻译标题队列并驱动代理完成翻译。
// 服务器本身不访问翻译接口：翻译请求通过采集代理的任务链路下发，
// 由能出网的代理执行（见 collector.Translate 与 fetcher.translateExecutor）。
package translate

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/internal/translator"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
)

// Translator 把一个批次的标题交给代理翻译并返回逐条结果，由 collector 实现。
type Translator func(ctx context.Context, items []protocol.TranslateItem) ([]protocol.TranslateItemResult, error)

// Service 串行扫描待翻译标题，按批交给代理翻译，并合并重复通知。
type Service struct {
	db        *gorm.DB
	translate Translator
	maxAge    time.Duration
	wake      chan struct{}
	delay     time.Duration
	cooldown  time.Duration

	mu            sync.Mutex
	cooldownUntil time.Time
	lastError     string
}

func NewService(db *gorm.DB, translate Translator, maxAge time.Duration) *Service {
	return &Service{
		db:        db,
		translate: translate,
		maxAge:    maxAge,
		wake:      make(chan struct{}, 1),
		delay:     500 * time.Millisecond,
		cooldown:  2 * time.Minute,
	}
}

func (s *Service) Notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) Run(ctx context.Context) {
	s.Notify()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			s.process(ctx)
		case <-ticker.C:
			s.process(ctx)
		}
	}
}

// available 在失败冷却期内返回 false，避免无代理或持续失败时打爆任务链路。
func (s *Service) available() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !time.Now().Before(s.cooldownUntil)
}

func (s *Service) recordFailure(err error) {
	s.mu.Lock()
	s.lastError = err.Error()
	s.cooldownUntil = time.Now().Add(s.cooldown)
	s.mu.Unlock()
	if err != nil {
		log.Printf("[translation] 批次失败，进入冷却: %v", err)
	}
}

func (s *Service) recordSuccess() {
	s.mu.Lock()
	s.lastError = ""
	s.cooldownUntil = time.Time{}
	s.mu.Unlock()
}

func (s *Service) enabled(ctx context.Context) bool {
	cfg, err := database.GetSettings(s.db.WithContext(ctx))
	if err != nil && ctx.Err() == nil {
		log.Printf("[translation] 读取配置失败: %v", err)
	}
	return err == nil && cfg.TranslationEnabled
}

// process 扫描保留期内未翻译的条目：无需翻译的直接落库原文，
// 需要翻译的累积成批交给代理。单次运行可处理多批，遇到失败即进入冷却。
func (s *Service) process(ctx context.Context) {
	if !s.enabled(ctx) || !s.available() {
		return
	}
	for ctx.Err() == nil && s.available() {
		var pending []models.Item
		query := s.db.WithContext(ctx).Select("id", "title").
			Where("translated_title IS NULL OR translated_title = ''")
		if s.maxAge > 0 {
			query = query.Where("COALESCE(published_at, created_at) > ?", time.Now().Add(-s.maxAge))
		}
		if err := query.Order("id ASC").Limit(2000).Find(&pending).Error; err != nil {
			if ctx.Err() == nil {
				log.Printf("[translation] 查询待翻译条目失败: %v", err)
			}
			return
		}

		batch, titles := s.buildBatch(ctx, pending)
		if len(batch) == 0 {
			return
		}
		results, err := s.translate(ctx, batch)
		if err != nil {
			if ctx.Err() == nil {
				s.recordFailure(err)
			}
			return
		}
		s.apply(ctx, results, titles)
		s.recordSuccess()

		timer := time.NewTimer(s.delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// buildBatch 过滤出需要翻译的标题（最多一个批次），并把无需翻译的条目
// 直接落库为原文，避免它们反复占用扫描窗口。
func (s *Service) buildBatch(ctx context.Context, pending []models.Item) ([]protocol.TranslateItem, map[uint]string) {
	batch := make([]protocol.TranslateItem, 0, protocol.MaxTranslateItems)
	titles := make(map[uint]string, len(batch))
	for _, item := range pending {
		if !translator.NeedsTranslation(item.Title) {
			s.db.WithContext(ctx).Model(&models.Item{}).
				Where("id = ? AND (translated_title IS NULL OR translated_title = '')", item.ID).
				Update("translated_title", item.Title)
			continue
		}
		batch = append(batch, protocol.TranslateItem{ItemID: item.ID, Title: item.Title})
		titles[item.ID] = item.Title
		if len(batch) >= protocol.MaxTranslateItems {
			break
		}
	}
	return batch, titles
}

// apply 写入成功译文；单条失败不写库，留待下一轮重试。
func (s *Service) apply(ctx context.Context, results []protocol.TranslateItemResult, titles map[uint]string) {
	for _, result := range results {
		if result.Error != "" || result.Text == "" {
			continue
		}
		title, ok := titles[result.ItemID]
		if !ok {
			continue
		}
		if err := s.db.WithContext(ctx).Model(&models.Item{}).
			Where("id = ? AND title = ?", result.ItemID, title).
			Update("translated_title", result.Text).Error; err != nil {
			log.Printf("[translation] 保存译文失败 item=%d: %v", result.ItemID, err)
		}
	}
}

// Retry 清除冷却并重新唤醒翻译，供管理页在修复代理后手动触发。
func (s *Service) Retry() {
	s.recordSuccess()
	s.Notify()
}
