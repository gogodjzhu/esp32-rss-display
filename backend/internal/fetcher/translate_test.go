package fetcher

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
)

func translateTask(t *testing.T, items ...protocol.TranslateItem) *protocol.Task {
	t.Helper()
	task := &protocol.Task{ID: "tr1", Kind: protocol.KindTranslate, Lease: "lease-tr", Deadline: time.Now().Add(30 * time.Second)}
	if err := task.SetPayload(protocol.TranslateRequest{Items: items}); err != nil {
		t.Fatal(err)
	}
	return task
}

func TestFetchTranslateTask(t *testing.T) {
	orig := translateTitle
	translateTitle = func(_ context.Context, title string) (string, error) {
		if title == "bad" {
			return "", errors.New("接口错误")
		}
		return "译:" + title, nil
	}
	defer func() { translateTitle = orig }()

	result, images, err := Fetch(context.Background(), translateTask(t,
		protocol.TranslateItem{ItemID: 7, Title: "Hello"},
		protocol.TranslateItem{ItemID: 8, Title: "bad"},
	))
	if err != nil {
		t.Fatalf("Fetch 返回错误: %v", err)
	}
	if len(images) != 0 {
		t.Fatalf("翻译不应产生图片: %d", len(images))
	}
	if result.TaskID != "tr1" || result.Lease != "lease-tr" {
		t.Fatalf("TaskID/Lease 未回填: %s/%s", result.TaskID, result.Lease)
	}
	var resp protocol.TranslateResponse
	if err := result.PayloadInto(&resp); err != nil {
		t.Fatalf("解析翻译结果失败: %v", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("应有 2 条结果: %+v", resp.Items)
	}
	if resp.Items[0].ItemID != 7 || resp.Items[0].Text != "译:Hello" {
		t.Fatalf("成功条目不符: %+v", resp.Items[0])
	}
	if resp.Items[1].ItemID != 8 || resp.Items[1].Error == "" {
		t.Fatalf("失败条目应只带错误: %+v", resp.Items[1])
	}
}

func TestFetchUnknownKind(t *testing.T) {
	_, _, err := Fetch(context.Background(), &protocol.Task{ID: "x", Kind: "nope"})
	if err == nil {
		t.Fatal("未知任务类型应返回错误")
	}
}

func TestFetchTranslateMissingPayload(t *testing.T) {
	_, _, err := Fetch(context.Background(), &protocol.Task{ID: "x", Kind: protocol.KindTranslate})
	if err == nil {
		t.Fatal("缺少 payload 应返回错误")
	}
}
