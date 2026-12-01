// 控制面 HTTP 客户端：资产上传与结果兜底上报。所有请求带令牌，
// 因此禁止跨源重定向，避免凭据随 3xx 泄漏到第三方站点。
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
)

const controlHTTPTimeout = 30 * time.Second

// uploadError 携带服务器返回的 HTTP 状态分类：409/410 视为任务终止，
// 401 视为认证失败（缓存保留，仅记录日志并重连）。
type uploadError struct {
	Status   int
	Message  string
	Terminal bool
	Auth     bool
}

func (e *uploadError) Error() string { return e.Message }

// newControlClient 创建带同源重定向限制的 HTTP 客户端。
func newControlClient() *http.Client {
	return &http.Client{
		Timeout: controlHTTPTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("重定向次数过多")
			}
			first := via[0]
			// 只允许同源重定向：令牌在 Authorization 头里，跨源跳转即泄漏
			if req.URL.Scheme != first.URL.Scheme || req.URL.Host != first.URL.Host {
				return fmt.Errorf("禁止跨源重定向: %s -> %s", first.URL, req.URL)
			}
			return nil
		},
	}
}

// uploadAsset 上传原始 JPEG 到 /openapi/v1/assets，返回服务器分配的
// 资产标识（完整小写 sha256 hex）。任务终止或认证失败通过 uploadError
// 区分，普通失败可重试。
func uploadAsset(ctx context.Context, client *http.Client, baseURL, token, taskID, lease string, jpeg []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(baseURL, "/")+"/openapi/v1/assets", bytes.NewReader(jpeg))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "image/jpeg")
	req.Header.Set("X-Task-ID", taskID)
	req.Header.Set("X-Task-Lease", lease)
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK:
		var reply protocol.AssetReply
		if err := json.Unmarshal(body, &reply); err != nil || reply.Asset == "" {
			return "", fmt.Errorf("资产上传响应无效: %s", strings.TrimSpace(string(body)))
		}
		return reply.Asset, nil
	case http.StatusConflict, http.StatusGone:
		// 服务器已终止该任务（如租约过期），缓存将被丢弃
		return "", &uploadError{Status: resp.StatusCode, Terminal: true,
			Message: fmt.Sprintf("资产上传被服务器终止: HTTP %d", resp.StatusCode)}
	case http.StatusUnauthorized:
		return "", &uploadError{Status: resp.StatusCode, Auth: true,
			Message: "资产上传认证失败 (401)"}
	default:
		return "", &uploadError{Status: resp.StatusCode,
			Message: fmt.Sprintf("资产上传失败: HTTP %d", resp.StatusCode)}
	}
}

// postResultFallback 通过 HTTP POST /openapi/v1/results 兜底上报结果，
// 服务器以 Ack JSON 应答：401 认证失败（保留缓存）、409/410 任务终止
// （清理缓存）、其余状态可重试。WebSocket 断连时的补偿通道。
func postResultFallback(ctx context.Context, client *http.Client, baseURL, token string, res *protocol.Result) (*protocol.Ack, error) {
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(baseURL, "/")+"/openapi/v1/results", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK:
		var ack protocol.Ack
		if err := json.Unmarshal(body, &ack); err != nil {
			return nil, fmt.Errorf("results 兜底响应无效: %s", strings.TrimSpace(string(body)))
		}
		return &ack, nil
	case http.StatusUnauthorized:
		return nil, &uploadError{Status: resp.StatusCode, Auth: true,
			Message: "结果兜底上报认证失败 (401)"}
	case http.StatusConflict, http.StatusGone:
		return nil, &uploadError{Status: resp.StatusCode, Terminal: true,
			Message: fmt.Sprintf("结果兜底上报被服务器终止: HTTP %d", resp.StatusCode)}
	default:
		return nil, &uploadError{Status: resp.StatusCode,
			Message: fmt.Sprintf("结果兜底上报失败: HTTP %d", resp.StatusCode)}
	}
}
