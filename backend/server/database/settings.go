package database

import (
	"errors"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrInvalidSettings = errors.New("兴趣配置不合法")
var ErrPreferencesRequired = errors.New("存在开启兴趣过滤的订阅源，兴趣偏好不能为空")

// SettingsPatch 中的空指针表示保留原值，显式的 false 和零阈值都会保存。
type SettingsPatch struct {
	TranslationEnabled  *bool
	InterestPreferences *string
	InterestThreshold   *float64
}

// LockSettings 在调用方事务中锁定同一行，串行化偏好清空与源过滤开启。
func LockSettings(tx *gorm.DB) (models.AppSettings, error) {
	cfg := models.AppSettings{ID: 1, InterestThreshold: 3, InterestRevision: 1}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&cfg).Error; err != nil {
		return cfg, err
	}
	var current models.AppSettings
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, 1).Error
	return current, err
}

func UpdateSettings(db *gorm.DB, patch SettingsPatch) (models.AppSettings, error) {
	if patch.InterestThreshold != nil {
		v := *patch.InterestThreshold
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 5 {
			return models.AppSettings{}, ErrInvalidSettings
		}
	}
	if patch.InterestPreferences != nil && (!utf8.ValidString(*patch.InterestPreferences) || utf8.RuneCountInString(*patch.InterestPreferences) > 2000) {
		return models.AppSettings{}, ErrInvalidSettings
	}
	var cfg models.AppSettings
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		cfg, err = LockSettings(tx)
		if err != nil {
			return err
		}
		updates := map[string]any{}
		if patch.TranslationEnabled != nil {
			updates["translation_enabled"] = *patch.TranslationEnabled
		}
		if patch.InterestThreshold != nil {
			updates["interest_threshold"] = *patch.InterestThreshold
		}
		if patch.InterestPreferences != nil {
			text := strings.TrimSpace(*patch.InterestPreferences)
			if text == "" {
				var count int64
				if err := tx.Model(&models.Feed{}).Where("interest_filter_enabled = ?", true).Count(&count).Error; err != nil {
					return err
				}
				if count > 0 {
					return ErrPreferencesRequired
				}
			}
			if text != cfg.InterestPreferences {
				updates["interest_preferences"] = text
				updates["interest_revision"] = gorm.Expr("interest_revision + 1")
			}
		}
		if len(updates) > 0 {
			if err := tx.Model(&models.AppSettings{}).Where("id = ?", 1).Updates(updates).Error; err != nil {
				return err
			}
		}
		cfg, err = GetSettings(tx)
		return err
	})
	return cfg, err
}
