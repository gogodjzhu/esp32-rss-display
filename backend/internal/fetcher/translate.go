package fetcher

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/internal/translator"
)

// translationClient 是代理侧共享的翻译客户端：Google 主接口优先，
// MyMemory 兜底，无需密钥。代理网络可直连 Google 翻译。
var translationClient = translator.NewClient()

// translateItemDelay 是批次内两次翻译请求之间的最小间隔，避免公开接口限流。
const translateItemDelay = 150 * time.Millisecond

// translateTitle 是可替换的翻译入口，测试用它注入桩实现，避免真实网络请求。
var translateTitle = func(ctx context.Context, title string) (string, error) {
	return translationClient.Translate(ctx, title)
}

// translateExecutor 处理 translate 任务：逐条翻译批次内的标题，
// 单条失败只标记该条，不影响同批其他条目；整任务级错误才返回 error。
func translateExecutor(ctx context.Context, task *protocol.Task) (*protocol.Result, map[string][]byte, error) {
	var req protocol.TranslateRequest
	if err := task.PayloadInto(&req); err != nil {
		return nil, nil, err
	}
	if len(req.Items) == 0 {
		return nil, nil, errors.New("翻译任务没有条目")
	}

	resp := protocol.TranslateResponse{Items: make([]protocol.TranslateItemResult, 0, len(req.Items))}
	for i, item := range req.Items {
		if ctx.Err() != nil {
			break
		}
		if i > 0 {
			timer := time.NewTimer(translateItemDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
			if ctx.Err() != nil {
				break
			}
		}
		text, err := translateTitle(ctx, item.Title)
		if err != nil {
			log.Printf("[fetcher] 翻译失败 task=%s item=%d: %v", task.ID, item.ItemID, err)
			resp.Items = append(resp.Items, protocol.TranslateItemResult{ItemID: item.ItemID, Error: err.Error()})
			continue
		}
		resp.Items = append(resp.Items, protocol.TranslateItemResult{ItemID: item.ItemID, Text: text})
	}

	result := &protocol.Result{}
	if err := result.SetPayload(resp); err != nil {
		return nil, nil, err
	}
	return result, nil, nil
}
