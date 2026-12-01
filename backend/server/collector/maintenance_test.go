package collector

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/server/models"
)

func TestMaintenanceRunsWithoutOnlineProxy(t *testing.T) {
	s, _, db := testService(t, 0)
	feed := models.Feed{Name: "历史源", URL: "https://example.com/rss", Enabled: true}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-100 * time.Hour)
	item := models.Item{FeedID: feed.ID, Title: "过期条目", URL: "https://example.com/old", PublishedAt: &old, ImagePath: "old/image.jpg"}
	if err := db.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.ItemRating{ItemID: item.ID, DeviceID: "test", Rating: 5}).Error; err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.imageDir, item.ImagePath)
	os.MkdirAll(filepath.Dir(path), 0755)
	os.WriteFile(path, []byte("expired"), 0644)
	s.maintain()
	var items, ratings int64
	db.Model(&models.Item{}).Count(&items)
	db.Model(&models.ItemRating{}).Count(&ratings)
	if items != 0 || ratings != 0 {
		t.Fatalf("无在线代理时清理未运行 items=%d ratings=%d", items, ratings)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("孤儿图片未清理 %v", err)
	}
}
