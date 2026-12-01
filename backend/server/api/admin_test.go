package api

// 管理页只读接口的测试：运行状态聚合、单源条目列表、订阅源预览与创建校验。
// 预览用本地 httptest 服务返回 RSS，不依赖外网。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
)

// mockCollector 记录 API 层转发的 URL/上下文与 Notify/Refresh 调用，
// 让主机测试完全不访问真实订阅源。
type mockCollector struct {
	mu        sync.Mutex
	previewFn func(context.Context, string) (*protocol.Preview, error)
	refreshFn func(context.Context, uint) error
	snapshot  protocol.Status

	previewURL string
	previewCtx context.Context
	refreshID  uint
	notified   int
}

func (m *mockCollector) Preview(ctx context.Context, url string) (*protocol.Preview, error) {
	m.mu.Lock()
	m.previewURL = url
	m.previewCtx = ctx
	m.mu.Unlock()
	if m.previewFn != nil {
		return m.previewFn(ctx, url)
	}
	return &protocol.Preview{URL: url}, nil
}

func (m *mockCollector) Refresh(ctx context.Context, feedID uint) error {
	m.mu.Lock()
	m.refreshID = feedID
	m.mu.Unlock()
	if m.refreshFn != nil {
		return m.refreshFn(ctx, feedID)
	}
	return nil
}

func (m *mockCollector) Notify() {
	m.mu.Lock()
	m.notified++
	m.mu.Unlock()
}

func (m *mockCollector) Snapshot() protocol.Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshot
}

func (m *mockCollector) lastPreview() (string, context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.previewURL, m.previewCtx
}

func (m *mockCollector) lastRefreshID() uint {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refreshID
}

func (m *mockCollector) notifyCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.notified
}

// installCollector 注入测试用采集器，用例结束后恢复原值，避免全局状态串扰。
func installCollector(t *testing.T, c Collector) {
	t.Helper()
	previous := activeCollector()
	SetCollector(c)
	t.Cleanup(func() { SetCollector(previous) })
}

// samplePreview 返回一份固定预览，模拟采集代理的解析结果。
func samplePreview(url string) *protocol.Preview {
	published := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	return &protocol.Preview{
		URL:         url,
		Title:       "示例订阅源",
		Description: "用于测试的订阅源",
		ItemCount:   2,
		Items: []protocol.PreviewItem{
			{Title: "第一条", URL: "https://example.com/1", PublishedAt: &published},
			{Title: "第二条", URL: "https://example.com/2"},
		},
	}
}

// dropFeedData 删除用例创建的订阅源及其关联数据，避免污染共享内存库
// 里的其它用例（曝光模型会扫描全表）。
func dropFeedData(t *testing.T, feedID uint) {
	t.Helper()
	t.Cleanup(func() {
		db := database.GetDB()
		var ids []uint
		db.Model(&models.Item{}).Where("feed_id = ?", feedID).Pluck("id", &ids)
		if len(ids) > 0 {
			db.Where("item_id IN ?", ids).Delete(&models.DeviceItemView{})
			db.Where("item_id IN ?", ids).Delete(&models.ItemRating{})
			db.Where("item_id IN ?", ids).Delete(&models.ItemNfcOpen{})
			db.Where("id IN ?", ids).Delete(&models.Item{})
		}
		db.Delete(&models.Feed{}, feedID)
	})
}

func TestAdminPreviewFeedForwardsToCollector(t *testing.T) {
	setupTestDB(t)
	mock := &mockCollector{
		previewFn: func(_ context.Context, url string) (*protocol.Preview, error) {
			return samplePreview(url), nil
		},
	}
	installCollector(t, mock)

	type ctxKey struct{}
	raw := "https://example.com/rss.xml"
	req := httptest.NewRequest(http.MethodPost, "/admin/feeds/preview",
		strings.NewReader(`{"url":"`+raw+`"}`))
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, "forwarded"))
	rec := httptest.NewRecorder()
	AdminPreviewFeed(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var preview feedPreview
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if preview.Title != "示例订阅源" {
		t.Fatalf("title = %q", preview.Title)
	}
	if preview.ItemCount != 2 || len(preview.Items) != 2 {
		t.Fatalf("items = %d/%d, want 2/2", preview.ItemCount, len(preview.Items))
	}
	if preview.Items[0].Title != "第一条" || preview.Items[0].URL != "https://example.com/1" {
		t.Fatalf("first item = %+v", preview.Items[0])
	}
	if preview.Items[0].PublishedAt == nil {
		t.Fatal("first item published_at 为空")
	}

	gotURL, gotCtx := mock.lastPreview()
	if gotURL != raw {
		t.Fatalf("转发 URL = %q, want %q", gotURL, raw)
	}
	if gotCtx == nil || gotCtx.Value(ctxKey{}) != "forwarded" {
		t.Fatalf("未透传请求上下文: %v", gotCtx)
	}
}

func TestAdminPreviewFeedWithoutCollector(t *testing.T) {
	setupTestDB(t)
	installCollector(t, nil)

	req := httptest.NewRequest(http.MethodPost, "/admin/feeds/preview",
		strings.NewReader(`{"url":"https://example.com/rss.xml"}`))
	rec := httptest.NewRecorder()
	AdminPreviewFeed(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503, body = %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPreviewFeedProxyTimeout(t *testing.T) {
	setupTestDB(t)
	installCollector(t, &mockCollector{
		previewFn: func(context.Context, string) (*protocol.Preview, error) {
			return nil, protocol.NewError(http.StatusGatewayTimeout, "采集代理拉取超时")
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/admin/feeds/preview",
		strings.NewReader(`{"url":"https://slow.example/rss"}`))
	rec := httptest.NewRecorder()
	AdminPreviewFeed(rec, req)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504, body = %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPreviewFeedUnknownErrorIs500(t *testing.T) {
	setupTestDB(t)
	installCollector(t, &mockCollector{
		previewFn: func(context.Context, string) (*protocol.Preview, error) {
			return nil, errors.New("采集器内部故障")
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/admin/feeds/preview",
		strings.NewReader(`{"url":"https://example.com/rss.xml"}`))
	rec := httptest.NewRecorder()
	AdminPreviewFeed(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500, body = %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPreviewFeedRejectsDuplicate(t *testing.T) {
	setupTestDB(t)
	mock := &mockCollector{}
	installCollector(t, mock)
	raw := "https://dup.example/rss.xml"

	feed := models.Feed{Name: "dup", URL: raw, Enabled: true, Version: 1}
	if err := database.GetDB().Create(&feed).Error; err != nil {
		t.Fatalf("create feed: %v", err)
	}
	dropFeedData(t, feed.ID)

	req := httptest.NewRequest(http.MethodPost, "/admin/feeds/preview",
		strings.NewReader(`{"url":"`+raw+`"}`))
	rec := httptest.NewRecorder()
	AdminPreviewFeed(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body = %s", rec.Code, rec.Body.String())
	}
	if got, _ := mock.lastPreview(); got != "" {
		t.Fatalf("重复 URL 不应调用采集器，实际转发 %q", got)
	}
}

// TestAdminPreviewFeedMakesNoUpstreamRequest 断言服务器不再自行请求订阅源：
// 即使 URL 指向可达的本地服务，预览也只由采集器执行。
func TestAdminPreviewFeedMakesNoUpstreamRequest(t *testing.T) {
	setupTestDB(t)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	installCollector(t, &mockCollector{
		previewFn: func(_ context.Context, url string) (*protocol.Preview, error) {
			return samplePreview(url), nil
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/admin/feeds/preview",
		strings.NewReader(`{"url":"`+srv.URL+`"}`))
	rec := httptest.NewRecorder()
	AdminPreviewFeed(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("服务器不应直接请求订阅源，实际命中 %d 次", got)
	}
}

func TestCreateFeedValidatesSource(t *testing.T) {
	setupTestDB(t)
	raw := "https://bad.example/rss.xml"
	mock := &mockCollector{
		previewFn: func(context.Context, string) (*protocol.Preview, error) {
			return nil, protocol.NewError(http.StatusUnprocessableEntity, "无法解析为有效的订阅源")
		},
	}
	installCollector(t, mock)

	req := httptest.NewRequest(http.MethodPost, "/v1/feeds",
		strings.NewReader(`{"name":"bad","url":"`+raw+`"}`))
	rec := httptest.NewRecorder()
	CreateFeed(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422, body = %s", rec.Code, rec.Body.String())
	}
	if got, _ := mock.lastPreview(); got != raw {
		t.Fatalf("创建校验应转发 URL，实际 %q", got)
	}

	var count int64
	database.GetDB().Model(&models.Feed{}).Where("url = ?", raw).Count(&count)
	if count != 0 {
		t.Fatalf("非法源不应入库，实际 %d 条", count)
	}
}

func TestCreateFeedAcceptsValidSource(t *testing.T) {
	setupTestDB(t)
	raw := "https://good.example/rss.xml"
	mock := &mockCollector{
		previewFn: func(_ context.Context, url string) (*protocol.Preview, error) {
			return samplePreview(url), nil
		},
	}
	installCollector(t, mock)

	req := httptest.NewRequest(http.MethodPost, "/v1/feeds",
		strings.NewReader(`{"name":"good","url":"`+raw+`"}`))
	rec := httptest.NewRecorder()
	CreateFeed(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201, body = %s", rec.Code, rec.Body.String())
	}

	var created models.Feed
	if err := database.GetDB().Where("url = ?", raw).First(&created).Error; err != nil {
		t.Fatalf("created feed: %v", err)
	}
	dropFeedData(t, created.ID)
	if created.Version != 1 {
		t.Fatalf("新源版本 = %d, want 1", created.Version)
	}
	if notify := mock.notifyCount(); notify != 1 {
		t.Fatalf("创建成功应通知采集器 1 次，实际 %d", notify)
	}
}

func TestCreateFeedDisabledSkipsPreview(t *testing.T) {
	setupTestDB(t)
	raw := "https://later.example/rss.xml"
	mock := &mockCollector{}
	installCollector(t, mock)

	req := httptest.NewRequest(http.MethodPost, "/v1/feeds",
		strings.NewReader(`{"name":"later","url":"`+raw+`","enabled":false}`))
	rec := httptest.NewRecorder()
	CreateFeed(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201, body = %s", rec.Code, rec.Body.String())
	}

	var created models.Feed
	if err := database.GetDB().Where("url = ?", raw).First(&created).Error; err != nil {
		t.Fatalf("created feed: %v", err)
	}
	dropFeedData(t, created.ID)
	if got, _ := mock.lastPreview(); got != "" {
		t.Fatalf("停用源创建不应调用预览，实际 %q", got)
	}
	if created.Enabled {
		t.Fatal("暂存源应为停用状态")
	}
	if notify := mock.notifyCount(); notify != 1 {
		t.Fatalf("创建成功应通知采集器 1 次，实际 %d", notify)
	}
}

func TestCreateFeedWithoutCollector(t *testing.T) {
	setupTestDB(t)
	installCollector(t, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/feeds",
		strings.NewReader(`{"name":"noproxy","url":"https://noproxy.example/rss.xml"}`))
	rec := httptest.NewRecorder()
	CreateFeed(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503, body = %s", rec.Code, rec.Body.String())
	}
}

// TestAdminFeedItems 覆盖排序、分页与单条目互动聚合。
func TestAdminFeedItems(t *testing.T) {
	setupTestDB(t)
	db := database.GetDB()

	feed := models.Feed{Name: "items", URL: "http://items.example/rss", Enabled: true}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatalf("create feed: %v", err)
	}
	dropFeedData(t, feed.ID)

	now := time.Now()
	old := now.Add(-2 * time.Hour)
	newer := now.Add(-1 * time.Hour)
	items := []models.Item{
		{FeedID: feed.ID, Title: "老", URL: "http://items.example/old", PublishedAt: &old},
		{FeedID: feed.ID, Title: "新", URL: "http://items.example/new", PublishedAt: &newer},
	}
	for i := range items {
		if err := db.Create(&items[i]).Error; err != nil {
			t.Fatalf("create item: %v", err)
		}
	}

	newest := items[1]
	db.Create(&models.DeviceItemView{DeviceID: "dev-x", ItemID: newest.ID, ShowCount: 3, LastShownAt: now})
	db.Create(&models.DeviceItemView{DeviceID: "dev-y", ItemID: newest.ID, ShowCount: 2, LastShownAt: now})
	db.Create(&models.ItemNfcOpen{ItemID: newest.ID, DeviceID: "dev-x", OpenCount: 2,
		FirstOpenAt: now, LastOpenAt: now})
	db.Create(&models.ItemRating{ItemID: newest.ID, DeviceID: "dev-x", Rating: 4, CreatedAt: now})
	db.Create(&models.ItemRating{ItemID: newest.ID, DeviceID: "dev-y", Rating: 2, CreatedAt: now})

	req := httptest.NewRequest(http.MethodGet, "/admin/feeds/"+strconv.FormatUint(uint64(feed.ID), 10)+"/items?limit=1", nil)
	req.SetPathValue("id", strconv.FormatUint(uint64(feed.ID), 10))
	rec := httptest.NewRecorder()
	AdminFeedItems(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var list adminItemList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if list.Total != 2 {
		t.Fatalf("total = %d, want 2", list.Total)
	}
	if len(list.Items) != 1 || !list.HasMore {
		t.Fatalf("items = %d has_more = %v, want 1/true", len(list.Items), list.HasMore)
	}
	first := list.Items[0]
	if first.Title != "新" {
		t.Fatalf("首条应为最新条目，得到 %q", first.Title)
	}
	if first.ImageURL != "/image/"+strconv.FormatUint(uint64(newest.ID), 10)+".jpg" {
		t.Fatalf("image_url = %q", first.ImageURL)
	}
	if first.ShowCount != 5 || first.NfcOpens != 2 {
		t.Fatalf("show = %d nfc = %d, want 5/2", first.ShowCount, first.NfcOpens)
	}
	if first.RatingCount != 2 || first.RatingAvg != 3 {
		t.Fatalf("rating = %d/%v, want 2/3", first.RatingCount, first.RatingAvg)
	}
}

func TestAdminStatusAggregatesFeedStats(t *testing.T) {
	setupTestDB(t)
	db := database.GetDB()

	feed := models.Feed{Name: "status", URL: "http://status.example/rss", Enabled: true}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatalf("create feed: %v", err)
	}
	dropFeedData(t, feed.ID)
	now := time.Now()
	pub := now.Add(-time.Hour)
	item := models.Item{FeedID: feed.ID, Title: "s", URL: "http://status.example/1", PublishedAt: &pub}
	if err := db.Create(&item).Error; err != nil {
		t.Fatalf("create item: %v", err)
	}
	db.Create(&models.DeviceItemView{DeviceID: "dev-s", ItemID: item.ID, ShowCount: 7, LastShownAt: now})
	db.Create(&models.ItemNfcOpen{ItemID: item.ID, DeviceID: "dev-s", OpenCount: 4,
		FirstOpenAt: now, LastOpenAt: now})
	db.Create(&models.ItemRating{ItemID: item.ID, DeviceID: "dev-s", Rating: 5, CreatedAt: now})

	rec := httptest.NewRecorder()
	AdminStatusHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var status AdminStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(status.ItemsByDay) != dailyChartDays {
		t.Fatalf("items_by_day = %d, want %d", len(status.ItemsByDay), dailyChartDays)
	}
	if today := status.ItemsByDay[len(status.ItemsByDay)-1]; today.Count < 1 {
		t.Fatalf("今天的桶计数 = %d, 至少应为 1", today.Count)
	}
	if status.FetchMinutes <= 0 {
		t.Fatalf("fetch_interval_minutes = %d", status.FetchMinutes)
	}
	if status.Ratings.Count < 1 || status.Ratings.Avg <= 0 {
		t.Fatalf("ratings = %+v", status.Ratings)
	}

	var target *FeedStatus
	for i := range status.Feeds {
		if status.Feeds[i].ID == feed.ID {
			target = &status.Feeds[i]
		}
	}
	if target == nil {
		t.Fatal("状态里缺少新建的订阅源")
	}
	if target.ItemsTotal != 1 || target.ItemsToday != 1 {
		t.Fatalf("items = %d/%d, want 1/1", target.ItemsTotal, target.ItemsToday)
	}
	if target.ShownTotal != 7 || target.NfcOpens != 4 {
		t.Fatalf("shown = %d nfc = %d, want 7/4", target.ShownTotal, target.NfcOpens)
	}
	if target.RatingCount != 1 || target.RatingAvg != 5 {
		t.Fatalf("rating = %d/%v, want 1/5", target.RatingCount, target.RatingAvg)
	}
	if target.LastNewItemAt == nil {
		t.Fatal("last_new_item_at 为空")
	}
	if target.LastNewItemAt.IsZero() {
		t.Fatal("last_new_item_at 不应是零值")
	}
	if time.Since(*target.LastNewItemAt) > time.Hour {
		t.Fatalf("last_new_item_at = %v，应接近当前时间", target.LastNewItemAt)
	}
}
