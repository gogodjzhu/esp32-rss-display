package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/interest"
	"github.com/esp32-rss-display/backend/server/models"
	"gorm.io/gorm"
)

func setupInterestAPI(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB, previousConfig, previousService := database.DB, config.AppConfig, activeInterestService()
	if err := database.Init(&config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "api.db")}); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	config.AppConfig = nil
	SetInterestService(nil)
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		sqlDB.Close()
		database.DB = previousDB
		config.AppConfig = previousConfig
		SetInterestService(previousService)
	})
	prefs, threshold := "喜欢嵌入式", 4.86
	if _, err := database.UpdateSettings(db, database.SettingsPatch{InterestPreferences: &prefs, InterestThreshold: &threshold}); err != nil {
		t.Fatal(err)
	}
	return db
}

func interestFeed(t *testing.T, db *gorm.DB, filtered bool) models.Feed {
	t.Helper()
	feed := models.Feed{Name: "interest", URL: "https://example.com/rss", Enabled: true, InterestFilterEnabled: filtered, Version: 1}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	return feed
}

func interestItem(t *testing.T, db *gorm.DB, feed models.Feed, score *float64, status string, age time.Duration) models.Item {
	t.Helper()
	cfg, _ := database.GetSettings(db)
	now := time.Now().Add(-age)
	item := models.Item{FeedID: feed.ID, Title: "新闻", URL: "https://example.com/" + strconv.FormatInt(time.Now().UnixNano(), 10), PublishedAt: &now, InterestScore: score, InterestStatus: status, InterestPolicy: currentInterestPolicy(cfg)}
	if err := db.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	return item
}

func interestNext(device string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/v1/device/"+device+"/next", nil)
	req.SetPathValue("device_id", device)
	rec := httptest.NewRecorder()
	GetNextItem(rec, req)
	return rec
}

func TestInterestNextThresholdSeenAndUnseen(t *testing.T) {
	db := setupInterestAPI(t)
	feed := interestFeed(t, db, true)
	below, edge, above := 4.859, 4.86, 4.9
	low := interestItem(t, db, feed, &below, "succeeded", time.Minute)
	boundary := interestItem(t, db, feed, &edge, "succeeded", 2*time.Minute)
	high := interestItem(t, db, feed, &above, "succeeded", 3*time.Minute)
	interestItem(t, db, feed, nil, "pending", time.Second)
	interestItem(t, db, feed, &above, "failed", time.Second)
	stale := interestItem(t, db, feed, &above, "succeeded", time.Second)
	db.Model(&stale).Update("interest_policy", "old-policy")
	for _, want := range []uint{boundary.ID, high.ID, boundary.ID} {
		rec := interestNext("interest-device")
		var resp NextItemResponse
		if rec.Code != 200 {
			t.Fatalf("next=%d %s", rec.Code, rec.Body.String())
		}
		json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.ItemID != want {
			t.Fatalf("兴趣过滤或轮播错误：got=%d want=%d", resp.ItemID, want)
		}
	}
	var count int64
	db.Model(&models.DeviceItemView{}).Where("item_id = ?", low.ID).Count(&count)
	if count != 0 {
		t.Fatal("低分条目被记录曝光")
	}
}

func TestInterestNextHistoryFallbackAndNoContent(t *testing.T) {
	db := setupInterestAPI(t)
	feed := interestFeed(t, db, true)
	low, high := 1.0, 4.9
	interestItem(t, db, feed, &low, "succeeded", 80*time.Hour)
	good := interestItem(t, db, feed, &high, "succeeded", 90*time.Hour)
	if rec := interestNext("history-device"); rec.Code != 200 {
		t.Fatalf("高分历史应可兜底：%d %s", rec.Code, rec.Body.String())
	}
	threshold := 5.0
	if _, err := database.UpdateSettings(db, database.SettingsPatch{InterestThreshold: &threshold}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		rec := interestNext("history-device")
		if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 || rec.Header().Get("Retry-After") != "30" {
			t.Fatalf("暂无内容应返回204：%d %s", rec.Code, rec.Body.String())
		}
	}
	var device models.Device
	db.First(&device, "device_id = ?", "history-device")
	if device.CurrentItemID == nil || *device.CurrentItemID != good.ID {
		t.Fatal("204推进了当前条目")
	}
	var view models.DeviceItemView
	db.Where("device_id = ?", "history-device").First(&view)
	if view.ShowCount != 1 {
		t.Fatalf("204累计曝光：%+v", view)
	}
}

func TestInterestNextZeroAndDisabledFilter(t *testing.T) {
	db := setupInterestAPI(t)
	feed := interestFeed(t, db, true)
	zero := 0.0
	item := interestItem(t, db, feed, &zero, "succeeded", time.Minute)
	interestItem(t, db, feed, nil, "pending", time.Second)
	if _, err := database.UpdateSettings(db, database.SettingsPatch{InterestThreshold: &zero}); err != nil {
		t.Fatal(err)
	}
	if got := nextItemID(t, "zero-device"); got != item.ID {
		t.Fatalf("零阈值错把待评分条目放行：%d", got)
	}
	plain := interestFeed(t, db, false)
	unscored := interestItem(t, db, plain, nil, "", time.Second)
	if got := nextItemID(t, "plain-device"); got != unscored.ID {
		t.Fatal("关闭过滤的源被错误拦截")
	}
}

func TestInterestNextPreferenceChangeInvalidatesScores(t *testing.T) {
	db := setupInterestAPI(t)
	feed := interestFeed(t, db, true)
	score := 5.0
	interestItem(t, db, feed, &score, "succeeded", time.Minute)
	if rec := interestNext("policy-device"); rec.Code != 200 {
		t.Fatalf("有效评分未推送：%d", rec.Code)
	}
	prefs := "只关注体育"
	if _, err := database.UpdateSettings(db, database.SettingsPatch{InterestPreferences: &prefs}); err != nil {
		t.Fatal(err)
	}
	if rec := interestNext("policy-device"); rec.Code != 204 {
		t.Fatalf("旧偏好结果被推送：%d", rec.Code)
	}
}

func TestInterestConfigPartialUpdateAndValidation(t *testing.T) {
	db := setupInterestAPI(t)
	update := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		PutAdminConfig(nil)(rec, httptest.NewRequest("PUT", "/admin/config", strings.NewReader(body)))
		return rec
	}
	if rec := update(`{"translation_enabled":true}`); rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	if rec := update(`{"interest_threshold":0}`); rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	cfg, _ := database.GetSettings(db)
	if !cfg.TranslationEnabled || cfg.InterestPreferences != "喜欢嵌入式" || cfg.InterestThreshold != 0 {
		t.Fatalf("部分更新覆盖其他配置：%+v", cfg)
	}
	for _, body := range []string{`{"interest_threshold":-0.1}`, `{"interest_threshold":5.1}`, `{"interest_threshold":null}`, `{"interest_preferences":null}`, `{"interest_preferences":123}`, `{"translation_enabled":false,"interest_threshold":6}`, `{"interest_preferences":"` + strings.Repeat("字", 2001) + `"}`} {
		if rec := update(body); rec.Code != 400 {
			t.Fatalf("非法配置未拒绝：%s %d", body[:min(len(body), 80)], rec.Code)
		}
	}
	cfg, _ = database.GetSettings(db)
	if !cfg.TranslationEnabled || cfg.InterestThreshold != 0 {
		t.Fatal("失败保存覆盖了原配置")
	}
	interestFeed(t, db, true)
	if rec := update(`{"interest_preferences":"  "}`); rec.Code != 400 {
		t.Fatal("允许开启过滤时清空偏好")
	}
}

func TestInterestFeedToggleValidatesConfiguration(t *testing.T) {
	db := setupInterestAPI(t)
	feed := interestFeed(t, db, false)
	update := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("PATCH", "/v1/feeds/1", strings.NewReader(`{"interest_filter_enabled":true}`))
		req.SetPathValue("id", strconv.Itoa(int(feed.ID)))
		rec := httptest.NewRecorder()
		UpdateFeed(rec, req)
		return rec
	}
	if rec := update(); rec.Code != 400 {
		t.Fatal("未配置密钥时允许开启过滤")
	}
	s := interest.NewService(db, config.DefaultInterestConfig(), 72*time.Hour, func(context.Context, string, string) (interest.Result, error) {
		return interest.Result{}, errors.New("测试不能调用上游")
	}, true)
	SetInterestService(s)
	if rec := update(); rec.Code != 200 {
		t.Fatalf("开关失败：%d %s", rec.Code, rec.Body.String())
	}
	var changed models.Feed
	db.First(&changed, feed.ID)
	if !changed.InterestFilterEnabled || changed.Version != feed.Version || !changed.Enabled {
		t.Fatalf("兴趣开关影响了采集配置：%+v", changed)
	}
	rec := httptest.NewRecorder()
	AdminStatusHandler(rec, httptest.NewRequest("GET", "/admin/status", nil))
	if !strings.Contains(rec.Body.String(), `"interest_filter_enabled":true`) {
		t.Fatal("管理列表遗漏过滤开关")
	}
}

func TestInterestAdminItemMarksStaleAndRescore(t *testing.T) {
	db := setupInterestAPI(t)
	feed := interestFeed(t, db, true)
	score := 4.86
	item := interestItem(t, db, feed, &score, "succeeded", time.Minute)
	s := interest.NewService(db, config.DefaultInterestConfig(), 72*time.Hour, func(context.Context, string, string) (interest.Result, error) { return interest.Result{}, nil }, true)
	SetInterestService(s)
	if err := s.Rescore(context.Background()); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/admin/feeds/1/items", nil)
	req.SetPathValue("id", strconv.Itoa(int(feed.ID)))
	rec := httptest.NewRecorder()
	AdminFeedItems(rec, req)
	var list adminItemList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || len(list.Items) != 1 || list.Items[0].ID != item.ID || !list.Items[0].InterestStale || list.Items[0].InterestScore == nil {
		t.Fatalf("旧评分未标记：%s", rec.Body.String())
	}
	if rec := interestNext("rescore-device"); rec.Code != 204 {
		t.Fatal("重评期间旧分数仍被推送")
	}
}

func TestInterestNextDatabaseFailureIsNotNoContent(t *testing.T) {
	db := setupInterestAPI(t)
	interestFeed(t, db, false)
	if err := db.Migrator().DropTable(&models.Item{}); err != nil {
		t.Fatal(err)
	}
	if rec := interestNext("db-error-device"); rec.Code != 500 {
		t.Fatalf("数据库故障被当作空内容：%d", rec.Code)
	}
}
