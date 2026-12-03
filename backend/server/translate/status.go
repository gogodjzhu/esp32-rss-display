package translate

import (
	"context"
	"time"

	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
)

// Status 的条目计数仅覆盖保留期；待翻译、处理中和失败互斥。
type Status struct {
	Enabled       bool       `json:"enabled"`
	Running       bool       `json:"running"`
	CoolingDown   bool       `json:"cooling_down"`
	Pending       int64      `json:"pending"`
	Processing    int64      `json:"processing"`
	Succeeded     int64      `json:"succeeded"`
	Skipped       int64      `json:"skipped"`
	Failed        int64      `json:"failed"`
	LastSuccessAt *time.Time `json:"last_success_at"`
	LastError     string     `json:"last_error"`
	NextRetryAt   *time.Time `json:"next_retry_at"`
}

func (s *Service) Snapshot(ctx context.Context) (Status, error) {
	settings, err := database.GetSettings(s.db.WithContext(ctx))
	if err != nil {
		return Status{}, err
	}
	s.mu.Lock()
	active := append([]uint(nil), s.activeIDs...)
	cooldownUntil, lastError := s.cooldownUntil, s.lastError
	s.mu.Unlock()
	status := Status{Enabled: settings.TranslationEnabled, Running: len(active) > 0, LastError: lastError}
	q := s.candidates(ctx)
	if len(active) > 0 {
		if err := s.candidates(ctx).Where(unfinished).Where("id IN ?", active).Count(&status.Processing).Error; err != nil {
			return Status{}, err
		}
		q = q.Where("id NOT IN ?", active)
	}
	if err := q.Select(`
		COALESCE(SUM(CASE WHEN (translated_title IS NULL OR translated_title = '') AND COALESCE(translation_error, '') = '' THEN 1 ELSE 0 END), 0) AS pending,
		COALESCE(SUM(CASE WHEN (translated_title IS NULL OR translated_title = '') AND COALESCE(translation_error, '') <> '' THEN 1 ELSE 0 END), 0) AS failed,
		COALESCE(SUM(CASE WHEN translated_title <> '' AND translated_title <> title THEN 1 ELSE 0 END), 0) AS succeeded,
		COALESCE(SUM(CASE WHEN translated_title <> '' AND translated_title = title THEN 1 ELSE 0 END), 0) AS skipped
	`).Scan(&status).Error; err != nil {
		return Status{}, err
	}
	var latest models.Item
	if err := s.candidates(ctx).Select("translation_completed_at").
		Where("translation_completed_at IS NOT NULL").Order("translation_completed_at DESC").Limit(1).Find(&latest).Error; err != nil {
		return Status{}, err
	}
	status.LastSuccessAt = latest.TranslationCompletedAt
	var failed models.Item
	if err := s.candidates(ctx).Select("translation_retry_at", "translation_error").Where(unfinished).
		Where("COALESCE(translation_error, '') <> ''").Order("translation_retry_at ASC").Limit(1).Find(&failed).Error; err != nil {
		return Status{}, err
	}
	if status.LastError == "" {
		status.LastError = failed.TranslationError
	}
	if status.Enabled {
		now := time.Now()
		if failed.TranslationRetryAt != nil && failed.TranslationRetryAt.After(now) {
			status.NextRetryAt = failed.TranslationRetryAt
		}
		if cooldownUntil.After(now) {
			status.CoolingDown = true
			// 整批冷却优先，单条重试不能早于全局恢复时间。
			if status.NextRetryAt == nil || cooldownUntil.After(*status.NextRetryAt) {
				status.NextRetryAt = &cooldownUntil
			}
		}
	}
	return status, nil
}
