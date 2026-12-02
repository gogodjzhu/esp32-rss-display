package database

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/esp32-rss-display/backend/server/models"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestInterestSettingsMigrationAndZeroPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	open := func() *gorm.DB {
		db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		if err != nil {
			t.Fatal(err)
		}
		sqlDB, _ := db.DB()
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { sqlDB.Close() })
		return db
	}
	db := open()
	for _, query := range []string{
		"CREATE TABLE app_settings (id integer PRIMARY KEY, translation_enabled numeric NOT NULL DEFAULT false)",
		"INSERT INTO app_settings(id,translation_enabled) VALUES (1,true)",
		"CREATE TABLE feeds (id integer PRIMARY KEY, name text, url text, enabled numeric)",
		"INSERT INTO feeds(id,name,url,enabled) VALUES (1,'旧源','https://example.com/rss',true)",
	} {
		if err := db.Exec(query).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AutoMigrate(&models.AppSettings{}, &models.Feed{}, &models.Item{}); err != nil {
		t.Fatal(err)
	}
	cfg, err := GetSettings(db)
	if err != nil || !cfg.TranslationEnabled || cfg.InterestThreshold != 3 || cfg.InterestPreferences != "" {
		t.Fatalf("旧配置迁移错误：%+v %v", cfg, err)
	}
	var feed models.Feed
	db.First(&feed, 1)
	if feed.InterestFilterEnabled {
		t.Fatal("迁移擅自开启了旧源过滤")
	}
	prefs, zero := "关注嵌入式", 0.0
	cfg, err = UpdateSettings(db, SettingsPatch{InterestPreferences: &prefs, InterestThreshold: &zero})
	if err != nil || cfg.InterestThreshold != 0 {
		t.Fatalf("未保存零阈值：%+v %v", cfg, err)
	}
	sqlDB, _ := db.DB()
	sqlDB.Close()
	db = open()
	cfg, err = GetSettings(db)
	if err != nil || cfg.InterestThreshold != 0 || cfg.InterestPreferences != prefs || !cfg.TranslationEnabled {
		t.Fatalf("重新连接后配置丢失：%+v %v", cfg, err)
	}
	if _, err := SaveSettings(db, false); err != nil {
		t.Fatal(err)
	}
	cfg, _ = GetSettings(db)
	if cfg.InterestThreshold != 0 || cfg.InterestPreferences != prefs {
		t.Fatal("翻译保存覆盖兴趣配置")
	}
	if err := db.Model(&feed).Update("interest_filter_enabled", true).Error; err != nil {
		t.Fatal(err)
	}
	empty := ""
	if _, err := UpdateSettings(db, SettingsPatch{InterestPreferences: &empty}); !errors.Is(err, ErrPreferencesRequired) {
		t.Fatalf("错误允许清空偏好：%v", err)
	}
}
