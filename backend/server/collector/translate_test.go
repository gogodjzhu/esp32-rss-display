package collector

import (
	"context"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/models"
)

// TestRemoteTranslate 验证翻译任务经代理链路下发与回报：服务器创建
// translate 任务，代理回报 payload，结果投递给同步等待者。
func TestRemoteTranslate(t *testing.T) {
	s, srv, _ := testService(t, 0)
	items := []protocol.TranslateItem{{ItemID: 1, Title: "Hello"}}

	if _, err := s.Translate(context.Background(), items); err == nil {
		t.Fatal("无在线代理仍成功")
	} else if e, ok := err.(*protocol.Error); !ok || e.Status != 503 {
		t.Fatalf("无代理错误类型不符: %v", err)
	}

	c := dialProxy(t, srv)
	done := make(chan error, 1)
	go func() {
		res, err := s.Translate(context.Background(), items)
		if err == nil && (len(res) != 1 || res[0].ItemID != 1 || res[0].Text != "你好") {
			done <- protocol.NewError(500, "翻译结果不符")
			return
		}
		done <- err
	}()

	task := readTask(t, c)
	if task.Kind != protocol.KindTranslate || task.FeedID != 0 {
		t.Fatalf("翻译任务不符 %+v", task)
	}
	var req protocol.TranslateRequest
	if err := task.PayloadInto(&req); err != nil || len(req.Items) != 1 || req.Items[0].ItemID != 1 || req.Items[0].Title != "Hello" {
		t.Fatalf("翻译请求负载不符: %+v err=%v", req, err)
	}

	result := protocol.Result{ID: newID(), TaskID: task.ID, Lease: task.Lease}
	if err := result.SetPayload(protocol.TranslateResponse{Items: []protocol.TranslateItemResult{{ItemID: 1, Text: "你好"}}}); err != nil {
		t.Fatal(err)
	}
	if ack := sendResult(t, c, result); !ack.Accepted {
		t.Fatalf("翻译结果被拒 %+v", ack)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestTranslateUnsupportedByProxy 验证代理声明的能力会被尊重：
// 只声明 fetch 的代理不会收到翻译任务。
func TestTranslateUnsupportedByProxy(t *testing.T) {
	s, srv, _ := testService(t, 0)
	dialProxyAs(t, srv, "test-proxy", testToken, 2, protocol.KindFetch)
	if _, err := s.Translate(context.Background(), []protocol.TranslateItem{{ItemID: 1, Title: "Hello"}}); err == nil {
		t.Fatal("代理未声明翻译能力仍可翻译")
	} else if e, ok := err.(*protocol.Error); !ok || e.Status != 503 {
		t.Fatalf("错误类型不符: %v", err)
	}
}

// TestTranslateTimeoutCancelsTask 验证等待超时后任务被取消，避免悬挂。
func TestTranslateTimeoutCancelsTask(t *testing.T) {
	s, srv, db := testService(t, 0)
	s.translateTimeout = 80 * time.Millisecond
	c := dialProxy(t, srv)
	done := make(chan error, 1)
	go func() {
		_, err := s.Translate(context.Background(), []protocol.TranslateItem{{ItemID: 1, Title: "Hello"}})
		done <- err
	}()
	task := readTask(t, c)
	if err := <-done; err == nil {
		t.Fatal("超时应返回错误")
	} else if e, ok := err.(*protocol.Error); !ok || e.Status != 504 {
		t.Fatalf("超时错误不符: %v", err)
	}
	var job models.FetchJob
	db.First(&job, "id = ?", task.ID)
	if job.State != "cancelled" {
		t.Fatalf("翻译任务未取消: %s", job.State)
	}
}
