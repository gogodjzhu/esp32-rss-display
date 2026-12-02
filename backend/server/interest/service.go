package interest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
)

// Policy 不包含阈值，改阈值立即生效；显式重评递增修订号以隔离在途请求。
func Policy(settings models.AppSettings, model string) string {
	if model == "" {
		model = DefaultModel
	}
	input, _ := json.Marshal([]any{settings.InterestPreferences, model, RulesVersion, settings.InterestRevision})
	sum := sha256.Sum256(input)
	return hex.EncodeToString(sum[:])
}

type ScoreFunc func(context.Context, string, string) (Result, error)

// Status 不包含密钥、偏好原文或供应商原始请求。
type Status struct {
	Configured    bool       `json:"configured"`
	Model         string     `json:"model"`
	Paused        bool       `json:"paused"`
	LastSuccessAt *time.Time `json:"last_success_at"`
	LastError     string     `json:"last_error"`
	Pending       int64      `json:"pending"`
	Processing    int64      `json:"processing"`
	Succeeded     int64      `json:"succeeded"`
	Failed        int64      `json:"failed"`
}

type Service struct {
	db            *gorm.DB
	cfg           config.InterestConfig
	maxAge        time.Duration
	score         ScoreFunc
	configured    bool
	wake          chan struct{}
	claimMu       sync.Mutex
	mu            sync.Mutex
	paused        bool
	lastError     string
	cooldownUntil time.Time
}

func NewService(db *gorm.DB, cfg config.InterestConfig, maxAge time.Duration, score ScoreFunc, configured bool) *Service {
	cfg = cfg.WithDefaults()
	return &Service{db: db, cfg: cfg, maxAge: maxAge, score: score, configured: configured && score != nil, wake: make(chan struct{}, cfg.Concurrency)}
}

func (s *Service) Model() string    { return s.cfg.Model }
func (s *Service) Configured() bool { return s.configured }

func (s *Service) Notify() {
	for range s.cfg.Concurrency {
		select {
		case s.wake <- struct{}{}:
		default:
			return
		}
	}
}

func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range s.cfg.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(15 * time.Second)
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
		}()
	}
	s.Notify()
	wg.Wait()
}

func (s *Service) available() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configured && !s.paused && !time.Now().Before(s.cooldownUntil)
}

// candidates 始终查询保留期内的开启过滤源，不依赖内存游标恢复任务。
func (s *Service) candidates(ctx context.Context) *gorm.DB {
	q := s.db.WithContext(ctx).Model(&models.Item{}).
		Where("feed_id IN (SELECT id FROM feeds WHERE interest_filter_enabled = ?)", true).
		Where("COALESCE(published_at, created_at) <= ?", time.Now())
	if s.maxAge > 0 {
		q = q.Where("COALESCE(published_at, created_at) > ?", time.Now().Add(-s.maxAge))
	}
	return q
}

func (s *Service) claim(ctx context.Context, settings models.AppSettings) (*models.Item, error) {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	if !s.available() {
		return nil, nil
	}
	now := time.Now()
	policy := Policy(settings, s.cfg.Model)
	var item models.Item
	err := s.candidates(ctx).Where(`interest_policy <> ? OR interest_status IN ('', 'pending') OR
		(interest_status = 'failed' AND (interest_retry_at IS NULL OR interest_retry_at <= ?)) OR
		(interest_status = 'processing' AND (interest_lease_until IS NULL OR interest_lease_until <= ?))`, policy, now, now).
		Order("COALESCE(published_at, created_at) DESC, id DESC").Limit(1).Find(&item).Error
	if err != nil || item.ID == 0 {
		return nil, err
	}
	attempts := item.InterestAttempts
	if item.InterestPolicy != policy {
		attempts = 0
	}
	// MySQL 默认以毫秒保存时间，领取值先截断，确保租约条件能精确匹配。
	lease := now.Add(time.Duration(s.cfg.TimeoutSeconds+30) * time.Second).Truncate(time.Millisecond)
	res := s.db.WithContext(ctx).Model(&models.Item{}).
		Where("id = ? AND title = ? AND interest_policy = ? AND interest_status = ?", item.ID, item.Title, item.InterestPolicy, item.InterestStatus).
		Updates(map[string]any{"interest_status": "processing", "interest_policy": policy, "interest_attempts": attempts,
			"interest_lease_until": lease, "interest_retry_at": nil, "interest_error": ""})
	if res.Error != nil || res.RowsAffected == 0 {
		return nil, res.Error
	}
	item.InterestPolicy = policy
	item.InterestStatus = "processing"
	item.InterestAttempts = attempts
	item.InterestLeaseUntil = &lease
	return &item, nil
}

func (s *Service) process(ctx context.Context) {
	for ctx.Err() == nil && s.available() {
		settings, err := database.GetSettings(s.db.WithContext(ctx))
		if err != nil {
			s.recordError("读取兴趣配置失败")
			return
		}
		if settings.InterestPreferences == "" {
			return
		}
		item, err := s.claim(ctx, settings)
		if err != nil {
			s.recordError("查询或领取兴趣评分失败")
			return
		}
		if item == nil {
			return
		}
		// 领取后再核对策略及开关，模型请求不占数据库连接或采集锁。
		current, err := database.GetSettings(s.db.WithContext(ctx))
		if err != nil {
			return
		}
		var feed models.Feed
		if err := s.db.WithContext(ctx).First(&feed, item.FeedID).Error; err != nil {
			continue
		}
		if Policy(current, s.cfg.Model) != item.InterestPolicy || !feed.InterestFilterEnabled {
			s.release(ctx, *item)
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.TimeoutSeconds)*time.Second)
		result, scoreErr := s.score(callCtx, item.Title, settings.InterestPreferences)
		cancel()
		if ctx.Err() != nil {
			return
		}
		// 防止注入的实现或未来客户端错误把无效值保存为可推送分数。
		if scoreErr == nil && (math.IsNaN(result.Score) || math.IsInf(result.Score, 0) || result.Score < 0 || result.Score > 5) {
			scoreErr = errors.New("Jev 返回的评分不合法")
		}
		if err := s.complete(ctx, *item, result, scoreErr); err != nil {
			s.recordError("保存兴趣评分失败")
			return
		}
	}
}

func ownedItem(db *gorm.DB, item models.Item) *gorm.DB {
	return db.Model(&models.Item{}).
		Where("id = ? AND title = ? AND interest_policy = ? AND interest_status = ? AND interest_lease_until = ?", item.ID, item.Title, item.InterestPolicy, "processing", item.InterestLeaseUntil)
}

func (s *Service) owned(ctx context.Context, item models.Item) *gorm.DB {
	return ownedItem(s.db.WithContext(ctx), item)
}

func (s *Service) release(ctx context.Context, item models.Item) {
	s.owned(ctx, item).Updates(map[string]any{"interest_status": "pending", "interest_lease_until": nil})
}

func (s *Service) complete(ctx context.Context, item models.Item, result Result, scoreErr error) error {
	now := time.Now()
	updates := map[string]any{"interest_lease_until": nil}
	var failureMessage string
	var pause bool
	var cooldown time.Time
	if scoreErr == nil {
		updates["interest_status"] = "succeeded"
		updates["interest_score"] = result.Score
		updates["interest_confidence"] = result.Confidence
		updates["interest_probabilities"] = result.Probabilities
		updates["interest_model"] = result.Model
		updates["interest_scored_at"] = now
		updates["interest_attempts"] = 0
		updates["interest_retry_at"] = nil
		updates["interest_error"] = ""
	} else {
		attempts := min(item.InterestAttempts+1, 16)
		delay := min(time.Duration(1<<min(attempts-1, 7))*30*time.Second, time.Hour)
		// 客户端错误只保留可控信息，不把密钥或用户标题写入错误日志。
		message := "Jev 评分失败，将自动重试"
		var apiErr *APIError
		if errors.As(scoreErr, &apiErr) {
			message = fmt.Sprintf("Jev 请求失败：HTTP %d", apiErr.StatusCode)
			if apiErr.RetryAfter > delay {
				delay = apiErr.RetryAfter
			}
			pause = apiErr.StatusCode == 401 || apiErr.StatusCode == 402 || apiErr.StatusCode == 403 || apiErr.StatusCode == 400 || apiErr.StatusCode == 404 || apiErr.StatusCode == 422
		}
		retryAt := now.Add(delay)
		updates["interest_status"] = "failed"
		updates["interest_attempts"] = attempts
		updates["interest_retry_at"] = retryAt
		updates["interest_error"] = message
		failureMessage = message
		if apiErr != nil && (apiErr.StatusCode == 429 || apiErr.StatusCode == 503) {
			cooldown = retryAt
		}
	}
	var accepted bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 与偏好修改及显式重评串行化，旧租约或已删除条目的失败也不能暂停新任务。
		current, err := database.LockSettings(tx)
		if err != nil {
			return err
		}
		if Policy(current, s.cfg.Model) != item.InterestPolicy {
			return ownedItem(tx, item).Updates(map[string]any{"interest_status": "pending", "interest_lease_until": nil}).Error
		}
		res := ownedItem(tx, item).Updates(updates)
		accepted = res.RowsAffected > 0
		return res.Error
	})
	if err != nil {
		return err
	}
	if accepted && failureMessage != "" {
		s.mu.Lock()
		s.lastError = failureMessage
		if pause {
			s.paused = true
		}
		if cooldown.After(s.cooldownUntil) {
			s.cooldownUntil = cooldown
		}
		s.mu.Unlock()
		log.Printf("[interest] item=%d %s", item.ID, failureMessage)
	}
	return nil
}

func (s *Service) recordError(message string) {
	s.mu.Lock()
	s.lastError = message
	s.mu.Unlock()
	log.Printf("[interest] %s", message)
}

func (s *Service) Snapshot(ctx context.Context) (Status, error) {
	s.mu.Lock()
	status := Status{Configured: s.configured, Model: s.cfg.Model, Paused: s.paused, LastError: s.lastError}
	s.mu.Unlock()
	if !s.configured {
		status.LastError = "未配置 OpenRouter API Key"
	}
	settings, err := database.GetSettings(s.db.WithContext(ctx))
	if err != nil {
		return status, err
	}
	policy := Policy(settings, s.cfg.Model)
	var counts []struct {
		InterestPolicy string
		InterestStatus string
		Total          int64
	}
	if err := s.candidates(ctx).Select("interest_policy, interest_status, COUNT(*) AS total").Group("interest_policy, interest_status").Scan(&counts).Error; err != nil {
		return status, err
	}
	for _, row := range counts {
		if row.InterestPolicy != policy {
			status.Pending += row.Total
			continue
		}
		switch row.InterestStatus {
		case "succeeded":
			status.Succeeded += row.Total
		case "failed":
			status.Failed += row.Total
		case "processing":
			status.Processing += row.Total
		default:
			status.Pending += row.Total
		}
	}
	var latest models.Item
	if err := s.db.WithContext(ctx).Select("interest_scored_at").Where("interest_scored_at IS NOT NULL").Order("interest_scored_at DESC").Limit(1).Find(&latest).Error; err != nil {
		return status, err
	}
	status.LastSuccessAt = latest.InterestScoredAt
	return status, nil
}

// Retry 仅重置失败任务，成功的零分条目不会因此重新计费。
func (s *Service) Retry(ctx context.Context) error {
	if err := s.candidates(ctx).Where("interest_status = ?", "failed").Updates(map[string]any{"interest_retry_at": nil, "interest_attempts": 0}).Error; err != nil {
		return err
	}
	s.mu.Lock()
	s.paused = false
	s.cooldownUntil = time.Time{}
	s.lastError = ""
	s.mu.Unlock()
	s.Notify()
	return nil
}

// Rescore 用修订号让旧结果立即失效；在途旧请求只能被丢弃。
func (s *Service) Rescore(ctx context.Context) error {
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := database.LockSettings(tx); err != nil {
			return err
		}
		return tx.Model(&models.AppSettings{}).Where("id = ?", 1).Update("interest_revision", gorm.Expr("interest_revision + 1")).Error
	}); err != nil {
		return err
	}
	return s.Retry(ctx)
}
