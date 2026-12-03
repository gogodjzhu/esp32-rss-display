// Package translate 维护待翻译标题队列并驱动代理完成翻译。
// 服务器本身不访问翻译接口，翻译请求通过采集代理的任务链路下发。
package translate

import (
	"context"
	"fmt"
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

// Service 串行扫描待翻译标题，单条失败独立冷却，不阻塞后续新标题。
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
	activeIDs     []uint
	activeCancel  context.CancelFunc
}

func NewService(db *gorm.DB, translate Translator, maxAge time.Duration) *Service {
	return &Service{
		db: db, translate: translate, maxAge: maxAge,
		wake: make(chan struct{}, 1), delay: 500 * time.Millisecond, cooldown: 2 * time.Minute,
	}
}

func (s *Service) Notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// ConfigChanged 在关闭开关时取消在途批次；普通入库通知不会打断任务。
func (s *Service) ConfigChanged() {
	if !s.enabled(context.Background()) {
		s.mu.Lock()
		if s.activeCancel != nil {
			s.activeCancel()
		}
		s.mu.Unlock()
	}
	s.Notify()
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
	log.Printf("[translation] 批次失败，进入冷却: %v", err)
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

func (s *Service) candidates(ctx context.Context) *gorm.DB {
	// 空标题没有可缓存的译文，排除后避免反复占用扫描窗口。
	q := s.db.WithContext(ctx).Model(&models.Item{}).Where("title <> ''")
	if s.maxAge > 0 {
		q = q.Where("COALESCE(published_at, created_at) > ?", time.Now().Add(-s.maxAge))
	}
	return q
}

const unfinished = "(translated_title IS NULL OR translated_title = '')"

func (s *Service) process(ctx context.Context) {
	for ctx.Err() == nil && s.available() && s.enabled(ctx) {
		var pending []models.Item
		err := s.candidates(ctx).Select("id", "title").Where(unfinished).
			Where("translation_retry_at IS NULL OR translation_retry_at <= ?", time.Now()).
			Order("id ASC").Limit(2000).Find(&pending).Error
		if err != nil {
			if ctx.Err() == nil {
				s.recordFailure(fmt.Errorf("查询待翻译条目失败: %w", err))
			}
			return
		}
		if len(pending) == 0 {
			return
		}
		batch, titles, err := s.buildBatch(ctx, pending)
		if err != nil {
			if ctx.Err() == nil {
				s.recordFailure(err)
			}
			return
		}
		if len(batch) == 0 {
			continue
		}
		results, err, cancelled := s.runBatch(ctx, batch)
		if cancelled || ctx.Err() != nil {
			return
		}
		if err == nil {
			err = s.apply(ctx, results, titles)
		}
		if err != nil {
			s.recordFailure(err)
			return
		}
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

// runBatch 先登记取消函数，再检查开关，覆盖关闭发生在领取与派发之间的竞态。
func (s *Service) runBatch(ctx context.Context, batch []protocol.TranslateItem) ([]protocol.TranslateItemResult, error, bool) {
	batchCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.activeCancel = cancel
	s.activeIDs = make([]uint, len(batch))
	for i, item := range batch {
		s.activeIDs[i] = item.ItemID
	}
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		s.activeCancel = nil
		s.activeIDs = nil
		s.mu.Unlock()
	}()
	if !s.enabled(batchCtx) {
		return nil, nil, true
	}
	results, err := s.translate(batchCtx, batch)
	return results, err, batchCtx.Err() != nil
}

// buildBatch 把无需翻译的标题直接缓存为原文，写库失败则停止，避免忙循环。
func (s *Service) buildBatch(ctx context.Context, pending []models.Item) ([]protocol.TranslateItem, map[uint]string, error) {
	batch := make([]protocol.TranslateItem, 0, protocol.MaxTranslateItems)
	titles := make(map[uint]string)
	for _, item := range pending {
		if !translator.NeedsTranslation(item.Title) {
			if err := s.db.WithContext(ctx).Model(&models.Item{}).
				Where("id = ? AND title = ? AND "+unfinished, item.ID, item.Title).
				Updates(map[string]any{"translated_title": item.Title, "translation_retry_at": nil, "translation_error": ""}).Error; err != nil {
				return nil, nil, fmt.Errorf("缓存原文失败: %w", err)
			}
			continue
		}
		batch = append(batch, protocol.TranslateItem{ItemID: item.ID, Title: item.Title})
		titles[item.ID] = item.Title
		if len(batch) >= protocol.MaxTranslateItems {
			break
		}
	}
	return batch, titles, nil
}

// apply 为单条失败及缺失结果保存重试时间；成功条目立即落库，其他标题继续推进。
func (s *Service) apply(ctx context.Context, results []protocol.TranslateItemResult, titles map[uint]string) error {
	byID := make(map[uint]protocol.TranslateItemResult, len(results))
	for _, result := range results {
		byID[result.ItemID] = result
	}
	now := time.Now()
	retryAt := now.Add(s.cooldown)
	for id, title := range titles {
		result, ok := byID[id]
		message := result.Error
		if !ok {
			message = "代理未返回该条目的翻译结果"
		} else if message == "" && result.Text == "" {
			message = "代理返回空译文"
		}
		updates := map[string]any{"translated_title": result.Text, "translation_completed_at": now,
			"translation_retry_at": nil, "translation_error": ""}
		if message != "" {
			updates = map[string]any{"translation_retry_at": retryAt, "translation_error": message}
		}
		res := s.db.WithContext(ctx).Model(&models.Item{}).
			Where("id = ? AND title = ? AND "+unfinished, id, title).Updates(updates)
		if res.Error != nil {
			return fmt.Errorf("保存翻译结果失败: %w", res.Error)
		}
		if message != "" && res.RowsAffected > 0 {
			log.Printf("[translation] 条目失败，等待重试 item=%d retry_at=%s: %s", id, retryAt.Format(time.RFC3339), message)
		}
	}
	return nil
}

// Retry 清除批次和条目的冷却时间，但保留错误，直至重试成功。
func (s *Service) Retry(ctx context.Context) error {
	if err := s.candidates(ctx).Where(unfinished).
		Update("translation_retry_at", nil).Error; err != nil {
		return err
	}
	s.recordSuccess()
	s.Notify()
	return nil
}
