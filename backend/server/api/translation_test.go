package api

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
	"github.com/esp32-rss-display/backend/server/translate"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestTranslationStatusAndRetry(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "translation.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.Item{}, &models.AppSettings{}); err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { sqlDB.Close() })
	retryAt := time.Now().Add(time.Hour)
	item := models.Item{Title: "Laravel Go", TranslationError: "翻译接口未返回中文", TranslationRetryAt: &retryAt}
	if err := db.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	service := translate.NewService(db, nil, 72*time.Hour)
	rec := httptest.NewRecorder()
	GetTranslationStatus(service)(rec, httptest.NewRequest("GET", "/admin/translation/status", nil))
	var status translate.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || rec.Code != 200 || status.Enabled || status.Failed != 1 || status.LastError == "" || status.NextRetryAt != nil {
		t.Fatalf("关闭时状态不符: code=%d body=%s err=%v", rec.Code, rec.Body.String(), err)
	}
	rec = httptest.NewRecorder()
	RetryTranslation(service)(rec, httptest.NewRequest("POST", "/admin/translation/retry", nil))
	if rec.Code != 409 {
		t.Fatalf("关闭时不应允许重试: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	GetTranslationStatus(service)(rec, httptest.NewRequest("GET", "/admin/translation/status", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || rec.Code != 200 || !status.Enabled || status.NextRetryAt == nil {
		t.Fatalf("开启时状态不符: code=%d body=%s err=%v", rec.Code, rec.Body.String(), err)
	}
	rec = httptest.NewRecorder()
	RetryTranslation(service)(rec, httptest.NewRequest("POST", "/admin/translation/retry", nil))
	if rec.Code != 200 {
		t.Fatalf("重试失败: %d %s", rec.Code, rec.Body.String())
	}
	var updated models.Item
	if err := db.First(&updated, item.ID).Error; err != nil || updated.TranslationRetryAt != nil || updated.TranslationError == "" {
		t.Fatalf("重试应解除冷却但保留错误，直到翻译成功: %+v err=%v", updated, err)
	}
}
