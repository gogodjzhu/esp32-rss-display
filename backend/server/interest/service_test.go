package interest

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/server/config"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func testService(t *testing.T, scorer ScoreFunc) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "interest.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&models.Feed{}, &models.Item{}, &models.AppSettings{}); err != nil {
		t.Fatal(err)
	}
	text := "喜欢嵌入式和开源软件"
	if _, err := database.UpdateSettings(db, database.SettingsPatch{InterestPreferences: &text}); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultInterestConfig()
	return NewService(db, cfg, 72*time.Hour, scorer, true), db
}

func testFeed(t *testing.T, db *gorm.DB, filter bool) models.Feed {
	t.Helper()
	feed := models.Feed{Name: "test", URL: "https://example.com/rss", Enabled: true, InterestFilterEnabled: filter}
	if err := db.Create(&feed).Error; err != nil {
		t.Fatal(err)
	}
	return feed
}

func testItem(t *testing.T, db *gorm.DB, feed models.Feed, title string, age time.Duration) models.Item {
	t.Helper()
	published := time.Now().Add(-age)
	item := models.Item{FeedID: feed.ID, Title: title, URL: "https://example.com/" + title, PublishedAt: &published}
	if err := db.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	return item
}

func loadItem(t *testing.T, db *gorm.DB, id uint) models.Item {
	t.Helper()
	var item models.Item
	if err := db.First(&item, id).Error; err != nil {
		t.Fatal(err)
	}
	return item
}

func TestServiceParallelClaimsAndShutdown(t *testing.T) {
	started := make(chan string, 4)
	release := make(chan struct{})
	s, db := testService(t, func(ctx context.Context, title, _ string) (Result, error) {
		started <- title
		select {
		case <-release:
			return Result{Score: 4.86, Model: "jev"}, nil
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	})
	feed := testFeed(t, db, true)
	first := testItem(t, db, feed, "并发一", time.Minute)
	second := testItem(t, db, feed, "并发二", 2*time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	seen := map[string]bool{}
	for range 2 {
		select {
		case title := <-started:
			seen[title] = true
		case <-ctx.Done():
			t.Fatal("并发任务未启动")
		}
	}
	if len(seen) != 2 {
		t.Fatal("同一条目被两个worker重复领取")
	}
	close(release)
	// 取消信号必须让所有评分工作协程及时退出。
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("后台服务取消后未退出")
	}
	// 取消时尚未提交的任务保留租约，重启后到期恢复；不能保存伪成功结果。
	for _, id := range []uint{first.ID, second.ID} {
		item := loadItem(t, db, id)
		if item.InterestStatus != "processing" && item.InterestStatus != "succeeded" {
			t.Fatalf("任务状态错误：%+v", item)
		}
	}
}

func TestServiceFiltersCandidatesAndPreservesZero(t *testing.T) {
	var titles []string
	s, db := testService(t, func(_ context.Context, title, preferences string) (Result, error) {
		if preferences != "喜欢嵌入式和开源软件" {
			t.Fatalf("偏好错误：%s", preferences)
		}
		titles = append(titles, title)
		return Result{Score: 0, Model: "typesafe/jev-test"}, nil
	})
	filtered := testFeed(t, db, true)
	plain := testFeed(t, db, false)
	item := testItem(t, db, filtered, "原标题", time.Minute)
	others := []models.Item{testItem(t, db, plain, "不评分", time.Minute), testItem(t, db, filtered, "已过期", 73*time.Hour), testItem(t, db, filtered, "未来", -time.Hour)}
	s.process(context.Background())
	s.process(context.Background())
	if len(titles) != 1 || titles[0] != item.Title {
		t.Fatalf("调用标题：%v", titles)
	}
	got := loadItem(t, db, item.ID)
	if got.InterestStatus != "succeeded" || got.InterestScore == nil || *got.InterestScore != 0 || got.InterestModel != "typesafe/jev-test" {
		t.Fatalf("评分未正确持久化：%+v", got)
	}
	for _, i := range others {
		if got := loadItem(t, db, i.ID); got.InterestStatus != "" {
			t.Fatalf("错误评分条目：%+v", got)
		}
	}
	status, err := s.Snapshot(context.Background())
	if err != nil || status.Succeeded != 1 || status.LastSuccessAt == nil {
		t.Fatalf("状态错误：%+v %v", status, err)
	}
}

func TestServicePreferenceChangeDiscardsInflightResult(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	s, db := testService(t, func(ctx context.Context, _ string, prefs string) (Result, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return Result{}, ctx.Err()
			}
			return Result{Score: 5, Model: "old"}, nil
		}
		if prefs != "只关注体育" {
			t.Errorf("使用旧偏好：%s", prefs)
		}
		return Result{Score: 0.25, Model: "new"}, nil
	})
	item := testItem(t, db, testFeed(t, db, true), "新闻", time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.process(ctx) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("未发起评分")
	}
	prefs := "只关注体育"
	if _, err := database.UpdateSettings(db, database.SettingsPatch{InterestPreferences: &prefs}); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("评分未完成")
	}
	got := loadItem(t, db, item.ID)
	if calls.Load() != 2 || got.InterestModel != "new" || got.InterestScore == nil || *got.InterestScore != 0.25 {
		t.Fatalf("旧结果覆盖新配置：%+v calls=%d", got, calls.Load())
	}
}

func TestServiceFailuresBackoffAndPause(t *testing.T) {
	var calls int
	s, db := testService(t, func(context.Context, string, string) (Result, error) {
		calls++
		return Result{}, &APIError{StatusCode: 403}
	})
	item := testItem(t, db, testFeed(t, db, true), "失败", time.Minute)
	s.process(context.Background())
	s.process(context.Background())
	got := loadItem(t, db, item.ID)
	status, err := s.Snapshot(context.Background())
	if err != nil || !status.Paused || calls != 1 || status.Failed != 1 || got.InterestRetryAt == nil || got.InterestScore != nil {
		t.Fatalf("失败状态：%+v item=%+v calls=%d err=%v", status, got, calls, err)
	}
	s.score = func(context.Context, string, string) (Result, error) {
		calls++
		return Result{Score: 4.86, Model: "jev"}, nil
	}
	if err := s.Retry(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.process(context.Background())
	got = loadItem(t, db, item.ID)
	if calls != 2 || got.InterestScore == nil || *got.InterestScore != 4.86 || got.InterestStatus != "succeeded" {
		t.Fatalf("重试失败：%+v calls=%d", got, calls)
	}
}

func TestServiceTransientFailureDoesNotBlockOtherItems(t *testing.T) {
	var calls int
	s, db := testService(t, func(_ context.Context, title, _ string) (Result, error) {
		calls++
		if title == "失败" {
			return Result{}, errors.New("network")
		}
		return Result{Score: 4, Model: "jev"}, nil
	})
	feed := testFeed(t, db, true)
	good := testItem(t, db, feed, "成功", 2*time.Minute)
	bad := testItem(t, db, feed, "失败", time.Minute)
	s.process(context.Background())
	s.process(context.Background())
	if calls != 2 {
		t.Fatalf("未遵守重试间隔：%d", calls)
	}
	if loadItem(t, db, good.ID).InterestStatus != "succeeded" || loadItem(t, db, bad.ID).InterestStatus != "failed" {
		t.Fatal("单条失败阻塞后续评分")
	}
}

func TestServiceExpiredLeaseRecoveryRejectsLateCompletion(t *testing.T) {
	s, db := testService(t, func(context.Context, string, string) (Result, error) { return Result{}, nil })
	item := testItem(t, db, testFeed(t, db, true), "恢复", time.Minute)
	settings, _ := database.GetSettings(db)
	first, err := s.claim(context.Background(), settings)
	if err != nil || first == nil {
		t.Fatalf("领取失败：%v", err)
	}
	past := time.Now().Add(-time.Minute)
	if err := db.Model(&models.Item{}).Where("id = ?", item.ID).Update("interest_lease_until", past).Error; err != nil {
		t.Fatal(err)
	}
	// 以新服务实例恢复数据库任务，模拟重启后重新领取。
	restarted := NewService(db, config.DefaultInterestConfig(), 72*time.Hour, s.score, true)
	second, err := restarted.claim(context.Background(), settings)
	if err != nil || second == nil {
		t.Fatalf("未恢复过期任务：%v", err)
	}
	if err := s.complete(context.Background(), *first, Result{Score: 5, Model: "late"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := loadItem(t, db, item.ID); got.InterestScore != nil {
		t.Fatal("过期租约结果被接受")
	}
	if err := restarted.complete(context.Background(), *second, Result{Score: 2.4, Model: "current"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := loadItem(t, db, item.ID); got.InterestModel != "current" {
		t.Fatalf("恢复失败：%+v", got)
	}
}

func TestServiceRescoreAndThresholdPolicy(t *testing.T) {
	var calls int
	s, db := testService(t, func(context.Context, string, string) (Result, error) {
		calls++
		return Result{Score: 4.86, Model: "jev"}, nil
	})
	item := testItem(t, db, testFeed(t, db, true), "重评", time.Minute)
	s.process(context.Background())
	before := loadItem(t, db, item.ID).InterestPolicy
	threshold := 0.0
	settings, err := database.UpdateSettings(db, database.SettingsPatch{InterestThreshold: &threshold})
	if err != nil || Policy(settings, s.Model()) != before {
		t.Fatalf("阈值改变了评分策略：%v", err)
	}
	s.process(context.Background())
	if calls != 1 {
		t.Fatal("仅改阈值重复计费")
	}
	if err := s.Rescore(context.Background()); err != nil {
		t.Fatal(err)
	}
	settings, _ = database.GetSettings(db)
	if Policy(settings, s.Model()) == before {
		t.Fatal("重评未失效旧结果")
	}
	s.process(context.Background())
	if calls != 2 || loadItem(t, db, item.ID).InterestPolicy == before {
		t.Fatal("重评未执行")
	}
}

func TestServiceDeletionAndDisabledSource(t *testing.T) {
	s, db := testService(t, func(context.Context, string, string) (Result, error) { t.Fatal("不应调用"); return Result{}, nil })
	feed := testFeed(t, db, true)
	item := testItem(t, db, feed, "删除", time.Minute)
	settings, _ := database.GetSettings(db)
	claimed, _ := s.claim(context.Background(), settings)
	if claimed == nil {
		t.Fatal("没有任务")
	}
	if err := db.Delete(&item).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.complete(context.Background(), *claimed, Result{Score: 4, Model: "jev"}, nil); err != nil {
		t.Fatal(err)
	}
	var count int64
	db.Model(&models.Item{}).Count(&count)
	if count != 0 {
		t.Fatal("评分结果复活了已删除条目")
	}
	testItem(t, db, feed, "关闭", time.Minute)
	db.Model(&feed).Update("interest_filter_enabled", false)
	s.process(context.Background())
}
