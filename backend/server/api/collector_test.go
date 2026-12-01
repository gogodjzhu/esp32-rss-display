package api

// 采集接口与管理页任务状态的测试：手动刷新、代理列表、任务状态映射，
// 以及订阅源变更时的版本自增。全部使用 mockCollector，不访问网络。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
)

func refreshRequest(t *testing.T, rawID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/feeds/"+rawID+"/refresh", nil)
	req.SetPathValue("id", rawID)
	rec := httptest.NewRecorder()
	AdminRefreshFeed(rec, req)
	return rec
}

func TestAdminRefreshFeedQueuesTask(t *testing.T) {
	mock := &mockCollector{}
	installCollector(t, mock)

	const feedID uint = 42
	rec := refreshRequest(t, strconv.FormatUint(uint64(feedID), 10))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202, body = %s", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["status"] != "queued" {
		t.Fatalf("status 字段 = %q, want queued", body["status"])
	}
	if got := mock.lastRefreshID(); got != feedID {
		t.Fatalf("刷新 feed id = %d, want %d", got, feedID)
	}
}

func TestAdminRefreshFeedPropagatesCollectorStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
	}{
		{name: "disabled", status: http.StatusConflict},
		{name: "missing", status: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installCollector(t, &mockCollector{
				refreshFn: func(_ context.Context, _ uint) error {
					return protocol.NewError(tc.status, "采集器状态")
				},
			})
			rec := refreshRequest(t, "7")
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.status, rec.Body.String())
			}
		})
	}
}

func TestAdminRefreshFeedWithoutCollector(t *testing.T) {
	installCollector(t, nil)
	rec := refreshRequest(t, "1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503, body = %s", rec.Code, rec.Body.String())
	}
}

func TestAdminRefreshFeedRejectsBadID(t *testing.T) {
	installCollector(t, &mockCollector{})
	rec := refreshRequest(t, "not-a-number")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
	}
}

func TestAdminProxies(t *testing.T) {
	seen := time.Now()
	installCollector(t, &mockCollector{
		snapshot: protocol.Status{Proxies: []protocol.ProxyStatus{
			{ID: "proxy-a", Online: true, Capacity: 4, Running: 2, LastSeen: seen},
		}},
	})

	rec := httptest.NewRecorder()
	AdminProxies(rec, httptest.NewRequest(http.MethodGet, "/admin/proxies", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var proxies []protocol.ProxyStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &proxies); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(proxies) != 1 || proxies[0].ID != "proxy-a" || proxies[0].Running != 2 {
		t.Fatalf("proxies = %+v", proxies)
	}
}

func TestAdminProxiesWithoutCollectorReturnsEmpty(t *testing.T) {
	installCollector(t, nil)
	rec := httptest.NewRecorder()
	AdminProxies(rec, httptest.NewRequest(http.MethodGet, "/admin/proxies", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var proxies []protocol.ProxyStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &proxies); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if proxies == nil || len(proxies) != 0 {
		t.Fatalf("proxies = %#v, want 空数组", proxies)
	}
}

func TestAdminStatusCollectorTaskState(t *testing.T) {
	setupTestDB(t)
	db := database.GetDB()

	next := time.Now().Add(10 * time.Minute)
	collecting := models.Feed{
		Name: "collecting", URL: "http://collect.example/rss", Enabled: true, Version: 1,
		LastProxyID: "proxy-a", NextFetchAt: &next, ImageFailures: 2,
	}
	idle := models.Feed{Name: "idle", URL: "http://idle.example/rss", Enabled: true, Version: 1}
	off := models.Feed{Name: "off", URL: "http://off.example/rss", Enabled: false, Version: 1}
	for _, feed := range []*models.Feed{&collecting, &idle, &off} {
		if err := db.Create(feed).Error; err != nil {
			t.Fatalf("create feed: %v", err)
		}
		dropFeedData(t, feed.ID)
	}

	installCollector(t, &mockCollector{
		snapshot: protocol.Status{
			Proxies: []protocol.ProxyStatus{
				{ID: "proxy-a", Online: true, Capacity: 4, Running: 1, LastSeen: time.Now()},
			},
			Feeds: []protocol.FeedTaskStatus{
				{FeedID: collecting.ID, State: "collecting", ProxyID: "proxy-a"},
			},
		},
	})

	rec := httptest.NewRecorder()
	AdminStatusHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var status AdminStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(status.Proxies) != 1 || status.Proxies[0].ID != "proxy-a" {
		t.Fatalf("proxies = %+v", status.Proxies)
	}

	byID := make(map[uint]FeedStatus, len(status.Feeds))
	for _, feed := range status.Feeds {
		byID[feed.ID] = feed
	}

	got := byID[collecting.ID]
	if got.FetchState != "collecting" {
		t.Fatalf("采集状态 = %q, want collecting", got.FetchState)
	}
	if got.LastProxyID != "proxy-a" || got.ImageFailures != 2 {
		t.Fatalf("节点/图片失败 = %q/%d", got.LastProxyID, got.ImageFailures)
	}
	if got.NextFetchAt == nil || got.NextFetchAt.Unix() != next.Unix() {
		t.Fatalf("next_fetch_at = %v, want %v", got.NextFetchAt, next)
	}
	if byID[idle.ID].FetchState != "waiting_proxy" {
		t.Fatalf("无任务源状态 = %q, want waiting_proxy", byID[idle.ID].FetchState)
	}
	if byID[off.ID].FetchState != "disabled" {
		t.Fatalf("禁用源状态 = %q, want disabled", byID[off.ID].FetchState)
	}
}

func TestAdminStatusTaskStateWithoutCollector(t *testing.T) {
	setupTestDB(t)
	installCollector(t, nil)

	rec := httptest.NewRecorder()
	AdminStatusHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var status AdminStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if status.Proxies == nil {
		t.Fatal("无采集器时 proxies 应为空数组而不是 null")
	}
	for _, feed := range status.Feeds {
		want := "waiting_proxy"
		if !feed.Enabled {
			want = "disabled"
		}
		if feed.FetchState != want {
			t.Fatalf("feed %d 状态 = %q, want %q", feed.ID, feed.FetchState, want)
		}
	}
}

func patchFeed(t *testing.T, id uint, body string) *httptest.ResponseRecorder {
	t.Helper()
	rawID := strconv.FormatUint(uint64(id), 10)
	req := httptest.NewRequest(http.MethodPatch, "/v1/feeds/"+rawID, strings.NewReader(body))
	req.SetPathValue("id", rawID)
	rec := httptest.NewRecorder()
	UpdateFeed(rec, req)
	return rec
}

func TestUpdateFeedBumpsVersionOnRealChange(t *testing.T) {
	setupTestDB(t)
	db := database.GetDB()

	next := time.Now().Add(time.Hour)
	errAt := time.Now().Add(-time.Hour)
	feed := models.Feed{
		Name: "ver", URL: "http://ver.example/rss", Enabled: true, Version: 1,
		ETag: `"etag-v1"`, LastModified: "Mon, 01 Nov 2026 00:00:00 GMT",
		NextFetchAt: &next, LastError: "旧错误", LastErrorAt: &errAt,
	}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatalf("create feed: %v", err)
	}
	dropFeedData(t, feed.ID)

	mock := &mockCollector{}
	installCollector(t, mock)

	// 名称变化 + URL 相同：不应自增版本，也不应清空条件缓存。
	rec := patchFeed(t, feed.ID, `{"name":"ver2","url":"http://ver.example/rss"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("改名 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var updated models.Feed
	if err := db.First(&updated, feed.ID).Error; err != nil {
		t.Fatalf("reload feed: %v", err)
	}
	if updated.Version != 1 {
		t.Fatalf("改名后版本 = %d, want 1", updated.Version)
	}
	if updated.ETag == "" || updated.NextFetchAt == nil {
		t.Fatalf("改名不应清空采集缓存: etag=%q next=%v", updated.ETag, updated.NextFetchAt)
	}
	if got := mock.notifyCount(); got != 1 {
		t.Fatalf("改名成功应通知采集器 1 次，实际 %d", got)
	}

	// URL 真实变化：版本 +1，并清理 etag/last_modified/错误/排期。
	rec = patchFeed(t, feed.ID, `{"url":"http://ver2.example/rss"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("换 URL status = %d, body = %s", rec.Code, rec.Body.String())
	}
	updated = models.Feed{}
	if err := db.First(&updated, feed.ID).Error; err != nil {
		t.Fatalf("reload feed: %v", err)
	}
	if updated.Version != 2 {
		t.Fatalf("换 URL 后版本 = %d, want 2", updated.Version)
	}
	if updated.ETag != "" || updated.LastModified != "" || updated.LastError != "" ||
		updated.LastErrorAt != nil || updated.NextFetchAt != nil {
		t.Fatalf("换 URL 应清空采集状态: %+v", updated)
	}
	if got := mock.notifyCount(); got != 2 {
		t.Fatalf("换 URL 成功应累计通知 2 次，实际 %d", got)
	}

	// 启用状态真实变化：同样自增版本，让仍在执行的旧任务失效。
	rec = patchFeed(t, feed.ID, `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("停用 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	updated = models.Feed{}
	if err := db.First(&updated, feed.ID).Error; err != nil {
		t.Fatalf("reload feed: %v", err)
	}
	if updated.Version != 3 {
		t.Fatalf("停用后版本 = %d, want 3", updated.Version)
	}
	if got := mock.notifyCount(); got != 3 {
		t.Fatalf("停用成功应累计通知 3 次，实际 %d", got)
	}
}

func TestDeleteFeedNotifiesCollector(t *testing.T) {
	setupTestDB(t)
	db := database.GetDB()

	feed := models.Feed{Name: "del", URL: "http://del.example/rss", Enabled: true, Version: 1}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatalf("create feed: %v", err)
	}

	mock := &mockCollector{}
	installCollector(t, mock)

	rawID := strconv.FormatUint(uint64(feed.ID), 10)
	req := httptest.NewRequest(http.MethodDelete, "/v1/feeds/"+rawID, nil)
	req.SetPathValue("id", rawID)
	rec := httptest.NewRecorder()
	DeleteFeed(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := mock.notifyCount(); got != 1 {
		t.Fatalf("删除成功应通知采集器 1 次，实际 %d", got)
	}
}
