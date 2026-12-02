package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
)

// TestAdminFeedItemsFilters 验证搜索和兴趣过滤先于分页，并与设备端使用相同的评分资格。
func TestAdminFeedItemsFilters(t *testing.T) {
	db := setupInterestAPI(t)
	feed := interestFeed(t, db, true)
	settings, err := database.GetSettings(db)
	if err != nil {
		t.Fatal(err)
	}
	low, edge, high, invalid := 4.859, 4.86, 4.9, 5.1
	now := time.Now()
	items := []models.Item{
		{Title: "Board ALPHA", TranslatedTitle: "控制器甲", InterestScore: &edge, InterestStatus: "succeeded"},
		{Title: "Board beta", TranslatedTitle: "控制器乙", InterestScore: &high, InterestStatus: "succeeded"},
		{Title: "Low board", TranslatedTitle: "低分控制器", InterestScore: &low, InterestStatus: "succeeded"},
		{Title: "Pending board", InterestStatus: "pending"},
		{Title: "Processing board", InterestScore: &high, InterestStatus: "processing"},
		{Title: "Failed board", InterestScore: &high, InterestStatus: "failed"},
		{Title: "Stale board", InterestScore: &high, InterestStatus: "succeeded", InterestPolicy: "old-policy"},
		{Title: "Missing score board", InterestStatus: "succeeded"},
		{Title: "Invalid score board", InterestScore: &invalid, InterestStatus: "succeeded"},
		{Title: "Literal 100%_! board", InterestScore: &high, InterestStatus: "succeeded"},
	}
	for i := range items {
		item := &items[i]
		item.FeedID = feed.ID
		item.URL = "https://example.com/board/" + strconv.Itoa(i)
		published := now.Add(-time.Duration(i) * time.Minute)
		item.PublishedAt = &published
		if item.InterestPolicy == "" {
			item.InterestPolicy = currentInterestPolicy(settings)
		}
		if err := db.Create(item).Error; err != nil {
			t.Fatal(err)
		}
	}
	// 同名的其他源条目不能混入搜索结果。
	otherFeed := models.Feed{Name: "other", URL: "https://other.example/rss"}
	if err := db.Create(&otherFeed).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Item{FeedID: otherFeed.ID, Title: "Board ALPHA", URL: "https://other.example/alpha"}).Error; err != nil {
		t.Fatal(err)
	}
	feedID := strconv.FormatUint(uint64(feed.ID), 10)
	fetch := func(query string) adminItemList {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/admin/feeds/"+feedID+"/items?"+query, nil)
		req.SetPathValue("id", feedID)
		rec := httptest.NewRecorder()
		AdminFeedItems(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var list adminItemList
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	for _, tc := range []struct {
		name, query string
		ids         []uint
		total       int64
		more        bool
	}{
		{"全部条目", "limit=2", []uint{items[0].ID, items[1].ID}, 10, true},
		{"隐藏关闭", "hide_filtered=false&limit=2", []uint{items[0].ID, items[1].ID}, 10, true},
		{"有效评分首屏", "hide_filtered=true&limit=1", []uint{items[0].ID}, 3, true},
		{"有效评分次屏", "hide_filtered=true&limit=1&offset=1", []uint{items[1].ID}, 3, true},
		{"有效评分尾屏", "hide_filtered=true&limit=1&offset=2", []uint{items[9].ID}, 3, false},
		{"英文忽略大小写", "q=bOaRd+AlPhA", []uint{items[0].ID}, 1, false},
		{"译文搜索", "q=" + url.QueryEscape(" 控制器 "), []uint{items[0].ID, items[1].ID, items[2].ID}, 3, false},
		{"组合搜索首屏", "hide_filtered=true&limit=1&q=" + url.QueryEscape("控制器"), []uint{items[0].ID}, 2, true},
		{"组合搜索尾屏", "hide_filtered=true&limit=1&offset=1&q=" + url.QueryEscape("控制器"), []uint{items[1].ID}, 2, false},
		{"通配符按字面搜索", "q=" + url.QueryEscape("%_!"), []uint{items[9].ID}, 1, false},
		{"空白搜索", "hide_filtered=true&q=+++", []uint{items[0].ID, items[1].ID, items[9].ID}, 3, false},
		{"没有匹配", "q=no-match", nil, 0, false},
		{"越过末页", "hide_filtered=true&offset=3", nil, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := fetch(tc.query)
			if list.Total != tc.total || list.HasMore != tc.more || len(list.Items) != len(tc.ids) {
				t.Fatalf("list=%+v want total=%d more=%v ids=%v", list, tc.total, tc.more, tc.ids)
			}
			for i, id := range tc.ids {
				if list.Items[i].ID != id {
					t.Fatalf("item[%d]=%d want=%d", i, list.Items[i].ID, id)
				}
			}
		})
	}

	// 阈值更新立即改变筛选；偏好更新立即使旧评分失效。
	threshold := 4.9
	if _, err := database.UpdateSettings(db, database.SettingsPatch{InterestThreshold: &threshold}); err != nil {
		t.Fatal(err)
	}
	if list := fetch("hide_filtered=true"); list.Total != 2 {
		t.Fatalf("修改阈值后 total=%d want=2", list.Total)
	}
	preferences := "新的兴趣偏好"
	if _, err := database.UpdateSettings(db, database.SettingsPatch{InterestPreferences: &preferences}); err != nil {
		t.Fatal(err)
	}
	if list := fetch("hide_filtered=true"); list.Total != 0 {
		t.Fatalf("修改偏好后 total=%d want=0", list.Total)
	}
	if err := db.Model(&feed).Update("interest_filter_enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	if list := fetch("hide_filtered=true"); list.Total != 10 {
		t.Fatalf("源关闭兴趣过滤后 total=%d want=10", list.Total)
	}
}

// TestAdminFeedItemsTranslation 验证标题展示遵循翻译开关，仅显示译文时附带原文提示。
func TestAdminFeedItemsTranslation(t *testing.T) {
	db := setupInterestAPI(t)
	feed := interestFeed(t, db, false)
	item := models.Item{FeedID: feed.ID, Title: "Original title", URL: "https://example.com/title"}
	if err := db.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		enabled                     bool
		translated, title, original string
	}{
		{true, "中文标题", "中文标题", "Original title"},
		{false, "中文标题", "Original title", ""},
		{true, "", "Original title", ""},
		{true, "Original title", "Original title", ""},
	} {
		if _, err := database.SaveSettings(db, tc.enabled); err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&item).Update("translated_title", tc.translated).Error; err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/admin/feeds/1/items", nil)
		req.SetPathValue("id", strconv.FormatUint(uint64(feed.ID), 10))
		rec := httptest.NewRecorder()
		AdminFeedItems(rec, req)
		var list adminItemList
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || len(list.Items) != 1 || list.Items[0].Title != tc.title || list.Items[0].OriginalTitle != tc.original {
			t.Fatalf("enabled=%v translated=%q response=%d %s", tc.enabled, tc.translated, rec.Code, rec.Body.String())
		}
	}
}
