package database

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/models"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func legacyDatabase(t *testing.T, duplicate bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE items (id integer PRIMARY KEY, feed_id integer, title text, url text, image_path text, published_at datetime, created_at datetime)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO items(id,feed_id,title,url) VALUES(42,1,'历史条目','https://example.com/Article')").Error; err != nil {
		t.Fatal(err)
	}
	if duplicate {
		if err := db.Exec("INSERT INTO items(id,feed_id,title,url) VALUES(43,1,'重复条目','https://example.com/Article')").Error; err != nil {
			t.Fatal(err)
		}
	}
	sqlDB, _ := db.DB()
	sqlDB.Close()
	return path
}

func TestLegacyIdentityMigrationPreservesIDs(t *testing.T) {
	path := legacyDatabase(t, false)
	if err := Init(&config.DatabaseConfig{Driver: "sqlite", DSN: path}); err != nil {
		t.Fatal(err)
	}
	db := GetDB()
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	var item models.Item
	if err := db.First(&item, 42).Error; err != nil {
		t.Fatal(err)
	}
	if item.Title != "历史条目" || len(item.URLHash) != 64 {
		t.Fatalf("迁移数据不符 %+v", item)
	}
	if err := db.Create(&models.Item{FeedID: 1, URL: item.URL}).Error; err == nil {
		t.Fatal("重复URL未被唯一索引拒绝")
	}
	if err := db.Create(&models.Item{FeedID: 1, URL: "https://example.com/article"}).Error; err != nil {
		t.Fatalf("URL大小写应精确区分 %v", err)
	}
}

func TestDuplicateLegacyMigrationDoesNotDeleteData(t *testing.T) {
	path := legacyDatabase(t, true)
	err := Init(&config.DatabaseConfig{Driver: "sqlite", DSN: path})
	if err == nil || !strings.Contains(err.Error(), "历史重复") {
		t.Fatalf("重复迁移应明确失败 %v", err)
	}
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	var count int64
	db.Model(&models.Item{}).Count(&count)
	if count != 2 {
		t.Fatalf("迁移删除了历史数据，剩余%d", count)
	}
}
