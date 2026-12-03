package translate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/database"
	"github.com/esp32-rss-display/backend/server/models"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func translationDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "translation.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.Item{}, &models.AppSettings{}); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	return db
}

// echoTranslator 返回逐条成功结果，并记录收到批次的条目数。
func echoTranslator(calls *int32, sizes *[]int) Translator {
	var mu sync.Mutex
	return func(_ context.Context, items []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		mu.Lock()
		*calls = *calls + 1
		*sizes = append(*sizes, len(items))
		mu.Unlock()
		out := make([]protocol.TranslateItemResult, 0, len(items))
		for _, it := range items {
			out = append(out, protocol.TranslateItemResult{ItemID: it.ItemID, Text: "译文：" + it.Title})
		}
		return out, nil
	}
}

func TestServiceBatchesCachesAndSkipsTitles(t *testing.T) {
	db := translationDB(t)
	var calls int32
	var sizes []int
	service := NewService(db, echoTranslator(&calls, &sizes), 72*time.Hour)
	service.delay = 0
	for i := 0; i < 40; i++ {
		if err := db.Create(&models.Item{Title: fmt.Sprintf("News %d", i)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-100 * time.Hour)
	for _, item := range []models.Item{
		{Title: "中文新闻"}, {Title: "AI 新闻"}, {Title: "Cached", TranslatedTitle: "已缓存"},
		{Title: "Expired", PublishedAt: &old},
	} {
		if err := db.Create(&item).Error; err != nil {
			t.Fatal(err)
		}
	}

	service.process(context.Background())
	if calls != 0 {
		t.Fatal("默认关闭时不应翻译")
	}
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	service.process(context.Background())
	if calls < 2 {
		t.Fatalf("40 条应分批翻译，实际批次 %d", calls)
	}
	for _, size := range sizes {
		if size == 0 || size > protocol.MaxTranslateItems {
			t.Fatalf("批次大小越界: %d", size)
		}
	}
	var item models.Item
	if err := db.First(&item, 1).Error; err != nil {
		t.Fatal(err)
	}
	if item.Title != "News 0" || item.TranslatedTitle != "译文：News 0" {
		t.Fatalf("原标题和译文应分开保存: %+v", item)
	}
	// 无需翻译的标题落库原文后不再进入队列。
	var cn models.Item
	if err := db.Where("title = ?", "中文新闻").First(&cn).Error; err != nil {
		t.Fatal(err)
	}
	if cn.TranslatedTitle != "中文新闻" {
		t.Fatalf("无需翻译的标题应落库原文: %+v", cn)
	}
	// 已缓存译文和超龄条目不参与翻译。
	before := calls
	service.process(context.Background())
	if calls != before {
		t.Fatalf("重复扫描不应再次请求: %d -> %d", before, calls)
	}
}

func TestServiceRetriesFailuresAndCoolsDown(t *testing.T) {
	db := translationDB(t)
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"First", "Second"} {
		if err := db.Create(&models.Item{Title: title}).Error; err != nil {
			t.Fatal(err)
		}
	}
	var calls int
	service := NewService(db, func(_ context.Context, items []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("接口暂不可用")
		}
		out := make([]protocol.TranslateItemResult, 0, len(items))
		for _, it := range items {
			out = append(out, protocol.TranslateItemResult{ItemID: it.ItemID, Text: "译文：" + it.Title})
		}
		return out, nil
	}, 72*time.Hour)
	service.delay = 0
	service.cooldown = time.Hour

	service.process(context.Background())
	var item models.Item
	db.First(&item, 1)
	if item.TranslatedTitle != "" {
		t.Fatal("失败不能写入译文缓存")
	}
	// 冷却期内不再重试。
	service.process(context.Background())
	if calls != 1 {
		t.Fatalf("冷却期内不应重试，calls=%d", calls)
	}
	// 手动重试后应补齐译文。
	if err := service.Retry(context.Background()); err != nil {
		t.Fatal(err)
	}
	service.process(context.Background())
	db.First(&item, 1)
	if item.TranslatedTitle == "" {
		t.Fatal("重试后应补齐之前失败的标题")
	}
}

func TestServiceNotifyAndCancellation(t *testing.T) {
	db := translationDB(t)
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Item{Title: "News"}).Error; err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	service := NewService(db, func(ctx context.Context, _ []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}, 72*time.Hour)
	// 重复唤醒必须合并且立即返回。
	for i := 0; i < 100; i++ {
		service.Notify()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); service.Run(ctx) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("后台任务未启动")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("取消后任务未停止")
	}
}

func TestItemFailuresCoolDownWithoutBlockingNewTitles(t *testing.T) {
	db := translationDB(t)
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= protocol.MaxTranslateItems; i++ {
		if err := db.Create(&models.Item{Title: fmt.Sprintf("News %d", i)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	attempts := map[uint]int{}
	service := NewService(db, func(_ context.Context, items []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		var results []protocol.TranslateItemResult
		for _, item := range items {
			attempts[item.ItemID]++
			result := protocol.TranslateItemResult{ItemID: item.ItemID, Error: "翻译接口未返回中文"}
			if item.ItemID > uint(protocol.MaxTranslateItems) {
				result.Error, result.Text = "", "正常译文"
			}
			results = append(results, result)
		}
		return results, nil
	}, 72*time.Hour)
	service.delay = 0
	service.cooldown = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	service.process(ctx)
	if ctx.Err() != nil {
		t.Fatal("失败条目形成重复派发循环")
	}
	for id, count := range attempts {
		if count != 1 {
			t.Fatalf("条目 %d 在冷却期内重复请求 %d 次", id, count)
		}
	}
	status, err := service.Snapshot(ctx)
	if err != nil || !status.Enabled || status.Failed != protocol.MaxTranslateItems || status.Succeeded != 1 || status.Pending != 0 || status.NextRetryAt == nil || status.LastSuccessAt == nil || status.LastError == "" {
		t.Fatalf("翻译状态不符: %+v err=%v", status, err)
	}
	// 冷却由数据库承载，重建服务后也不能立即重试失败标题。
	restarted := NewService(db, service.translate, 72*time.Hour)
	restarted.process(ctx)
	if attempts[1] != 1 {
		t.Fatal("重建服务丢失了单条重试时间")
	}
	// 手动重试清除条目冷却，成功后应清理错误并刷新统计。
	service.translate = func(_ context.Context, items []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		var results []protocol.TranslateItemResult
		for _, item := range items {
			results = append(results, protocol.TranslateItemResult{ItemID: item.ItemID, Text: "重试成功"})
		}
		return results, nil
	}
	if err := service.Retry(ctx); err != nil {
		t.Fatal(err)
	}
	service.process(ctx)
	status, err = service.Snapshot(ctx)
	if err != nil || status.Failed != 0 || status.Succeeded != protocol.MaxTranslateItems+1 || status.LastError != "" || status.NextRetryAt != nil {
		t.Fatalf("重试后的状态不符: %+v err=%v", status, err)
	}
}

func TestMissingTranslationResultsCoolDown(t *testing.T) {
	db := translationDB(t)
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"First", "Second"} {
		if err := db.Create(&models.Item{Title: title}).Error; err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	service := NewService(db, func(_ context.Context, items []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		calls++
		return []protocol.TranslateItemResult{{ItemID: items[0].ItemID, Text: "成功译文"}}, nil
	}, 72*time.Hour)
	service.delay = 0
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	service.process(ctx)
	status, err := service.Snapshot(ctx)
	if calls != 1 || err != nil || status.Failed != 1 || status.Succeeded != 1 || status.NextRetryAt == nil {
		t.Fatalf("部分结果未正确处理: calls=%d status=%+v err=%v", calls, status, err)
	}
}

func TestDisableStopsFollowingTranslationBatches(t *testing.T) {
	db := translationDB(t)
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= protocol.MaxTranslateItems; i++ {
		if err := db.Create(&models.Item{Title: fmt.Sprintf("Headline %d", i)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	service := NewService(db, func(_ context.Context, items []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		calls++
		if _, err := database.SaveSettings(db, false); err != nil {
			t.Fatal(err)
		}
		var results []protocol.TranslateItemResult
		for _, item := range items {
			results = append(results, protocol.TranslateItemResult{ItemID: item.ItemID, Text: "成功译文"})
		}
		return results, nil
	}, 72*time.Hour)
	service.delay = 0
	service.process(context.Background())
	status, err := service.Snapshot(context.Background())
	if calls != 1 || err != nil || status.Enabled || status.Pending != 1 {
		t.Fatalf("关闭后仍派发批次: calls=%d status=%+v err=%v", calls, status, err)
	}
}

func TestConfigChangedCancelsInFlightTranslation(t *testing.T) {
	db := translationDB(t)
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Item{Title: "News"}).Error; err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	service := NewService(db, func(ctx context.Context, _ []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}, 72*time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); service.process(ctx) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("翻译任务未开始")
	}
	status, err := service.Snapshot(ctx)
	if err != nil || !status.Running || status.Processing != 1 || status.Pending != 0 {
		t.Fatalf("在途状态不符: %+v err=%v", status, err)
	}
	if _, err := database.SaveSettings(db, false); err != nil {
		t.Fatal(err)
	}
	service.ConfigChanged()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("关闭开关后没有取消在途任务")
	}
	status, err = service.Snapshot(ctx)
	if err != nil || status.Enabled || status.Running || status.Processing != 0 || status.Pending != 1 || status.Failed != 0 || status.LastError != "" {
		t.Fatalf("主动取消不应视为翻译故障: %+v err=%v", status, err)
	}
}

func TestSnapshotSkipsExpiredAndEmptyTitles(t *testing.T) {
	db := translationDB(t)
	old := time.Now().Add(-100 * time.Hour)
	for _, item := range []models.Item{
		{Title: "中文标题"}, {Title: ""}, {Title: "Old", PublishedAt: &old},
	} {
		if err := db.Create(&item).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := database.SaveSettings(db, true); err != nil {
		t.Fatal(err)
	}
	service := NewService(db, func(context.Context, []protocol.TranslateItem) ([]protocol.TranslateItemResult, error) {
		t.Fatal("无需翻译的标题不应请求代理")
		return nil, nil
	}, 72*time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	service.process(ctx)
	status, err := service.Snapshot(ctx)
	if err != nil || status.Skipped != 1 || status.Pending != 0 || status.Failed != 0 || ctx.Err() != nil {
		t.Fatalf("状态统计口径不符: %+v err=%v", status, err)
	}
}
