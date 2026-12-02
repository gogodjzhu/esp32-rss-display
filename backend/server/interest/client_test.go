package interest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const validResponseJSON = `{"id":"gen-dec-test","model":"typesafe/jev-1.13-20260917","provider":"TypeSafe",` +
	`"answers":{"interest":{"type":"score","score":4.86,"confidence":0.93,` +
	`"probabilities":{"0":0.01,"1":0.02,"2":0.03,"3":0.04,"4":0.06,"5":0.84}}},` +
	`"usage":{"input_tokens":10,"output_tokens":5}}`

// scoreWithHandler 启动 httptest 服务器并执行一次评分请求。
func scoreWithHandler(t *testing.T, apiKey string, handler http.HandlerFunc) (Result, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := NewClient(apiKey, DefaultModel, 2*time.Second)
	client.Endpoint = server.URL
	return client.Score(context.Background(), "测试标题", "测试偏好")
}

// TestClientScoreRequestAndResult 校验鉴权、路径、请求结构和 4.86 小数结果。
func TestClientScoreRequestAndResult(t *testing.T) {
	const (
		apiKey      = "sk-or-test-secret"
		model       = "~typesafe/jev-latest"
		title       = "Go 1.26 发布"
		preferences = "喜欢 Go、开源与工程实践"
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("请求方法 = %q，期望 POST", r.Method)
		}
		if r.URL.Path != "/api/alpha/decisions" {
			t.Errorf("请求路径 = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
			t.Errorf("Content-Type = %q", got)
		}

		var request struct {
			Model string `json:"model"`
			State struct {
				Preferences string `json:"preferences"`
				Title       string `json:"title"`
			} `json:"state"`
			Questions map[string]struct {
				Type         string   `json:"type"`
				Instructions string   `json:"instructions"`
				Criteria     []string `json:"criteria"`
			} `json:"questions"`
			Messages json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("解析请求失败: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if request.Model != model {
			t.Errorf("model = %q，期望 %q", request.Model, model)
		}
		if request.State.Title != title {
			t.Errorf("state.title = %q", request.State.Title)
		}
		if request.State.Preferences != preferences {
			t.Errorf("state.preferences = %q", request.State.Preferences)
		}
		if len(request.Messages) != 0 {
			t.Error("不应使用 Chat Completions 的 messages 字段")
		}
		question, ok := request.Questions[QuestionKey]
		if !ok {
			t.Errorf("缺少 questions.%s", QuestionKey)
		}
		if question.Type != "score" {
			t.Errorf("问题类型 = %q，期望 score", question.Type)
		}
		if question.Instructions == "" {
			t.Error("instructions 不能为空")
		}
		if len(question.Criteria) != 6 {
			t.Errorf("criteria 数量 = %d，期望 6", len(question.Criteria))
		} else {
			for level, criteria := range question.Criteria {
				if strings.TrimSpace(criteria) == "" {
					t.Errorf("第 %d 级标准不能为空", level)
				}
			}
			if !strings.Contains(question.Criteria[0], "排除") || !strings.Contains(question.Criteria[5], "核心兴趣") {
				t.Error("评分等级应从排除主题到高度符合核心兴趣")
			}
		}

		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, validResponseJSON)
	}))
	defer server.Close()

	client := NewClient(apiKey, model, 2*time.Second)
	client.Endpoint = server.URL
	result, err := client.Score(context.Background(), title, preferences)
	if err != nil {
		t.Fatalf("Score 失败: %v", err)
	}
	if math.Abs(result.Score-4.86) > 1e-9 {
		t.Errorf("Score = %v，期望 4.86", result.Score)
	}
	if result.Confidence == nil || math.Abs(*result.Confidence-0.93) > 1e-9 {
		t.Errorf("Confidence = %v，期望 0.93", result.Confidence)
	}
	if result.Model != "typesafe/jev-1.13-20260917" {
		t.Errorf("Model = %q", result.Model)
	}
	var probabilities map[string]float64
	if err := json.Unmarshal([]byte(result.Probabilities), &probabilities); err != nil {
		t.Fatalf("Probabilities 不是 JSON 对象: %v", err)
	}
	if math.Abs(probabilities["5"]-0.84) > 1e-9 {
		t.Errorf("probabilities[5] = %v", probabilities["5"])
	}
}

// TestClientResultValidation 覆盖 0 分、缺失字段、越界、错误类型和坏 JSON 等响应校验。
func TestClientResultValidation(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr bool
		check   func(*testing.T, Result)
	}{
		{
			name: "decimal",
			body: `{"model":"m","answers":{"interest":{"type":"score","score":4.86,` +
				`"confidence":0.5,"probabilities":{"5":0.5}}}}`,
			check: func(t *testing.T, result Result) {
				if math.Abs(result.Score-4.86) > 1e-9 {
					t.Errorf("Score = %v", result.Score)
				}
			},
		},
		{
			name: "zero",
			body: `{"model":"m","answers":{"interest":{"type":"score","score":0}}}`,
			check: func(t *testing.T, result Result) {
				if result.Score != 0 {
					t.Errorf("Score = %v", result.Score)
				}
				if result.Confidence != nil {
					t.Errorf("Confidence = %v，期望 nil", *result.Confidence)
				}
				if result.Probabilities != "" {
					t.Errorf("Probabilities = %q，期望空串", result.Probabilities)
				}
			},
		},
		{
			name: "max_values",
			body: `{"model":"m","answers":{"interest":{"type":"score","score":5,` +
				`"confidence":1,"probabilities":null}}}`,
			check: func(t *testing.T, result Result) {
				if result.Score != 5 {
					t.Errorf("Score = %v", result.Score)
				}
				if result.Confidence == nil || *result.Confidence != 1 {
					t.Errorf("Confidence = %v", result.Confidence)
				}
				if result.Probabilities != "" {
					t.Errorf("Probabilities = %q", result.Probabilities)
				}
			},
		},
		{name: "missing_score", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","confidence":0.5}}}`},
		{name: "score_above_range", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":5.01}}}`},
		{name: "score_below_range", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":-0.01}}}`},
		{name: "score_null", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":null}}}`},
		{name: "score_string", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":"4"}}}`},
		{name: "wrong_type", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"choice","score":3}}}`},
		{name: "refusal_type", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"refusal"}}}`},
		{name: "missing_answer", wantErr: true,
			body: `{"model":"m","answers":{}}`},
		{name: "missing_answers", wantErr: true,
			body: `{"model":"m"}`},
		{name: "answers_null", wantErr: true,
			body: `{"model":"m","answers":null}`},
		{name: "missing_model", wantErr: true,
			body: `{"answers":{"interest":{"type":"score","score":3}}}`},
		{name: "blank_model", wantErr: true,
			body: `{"model":"  ","answers":{"interest":{"type":"score","score":3}}}`},
		{name: "nonfinite_bad_json", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":NaN}}}`},
		{name: "overflow_number", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":1e400}}}`},
		{name: "confidence_above_one", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":3,"confidence":1.01}}}`},
		{name: "confidence_below_zero", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":3,"confidence":-0.01}}}`},
		{name: "confidence_string", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":3,"confidence":"0.5"}}}`},
		{name: "probabilities_not_object", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":3,"probabilities":"bad"}}}`},
		{name: "top_level_array", wantErr: true,
			body: `[]`},
		{name: "trailing_garbage", wantErr: true,
			body: `{"model":"m","answers":{"interest":{"type":"score","score":3}}} {}`},
		{name: "empty_body", wantErr: true,
			body: ``},
		{name: "null_body", wantErr: true,
			body: `null`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := scoreWithHandler(t, "sk-test", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, tc.body)
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望错误，得到结果 %+v", result)
				}
				return
			}
			if err != nil {
				t.Fatalf("Score 失败: %v", err)
			}
			if tc.check != nil {
				tc.check(t, result)
			}
		})
	}
}

// TestClientAPIErrors 覆盖 429、403、401/402 以及错误消息的脱敏。
func TestClientAPIErrors(t *testing.T) {
	const apiKey = "sk-or-secret-key"

	t.Run("429_seconds", func(t *testing.T) {
		result, err := scoreWithHandler(t, apiKey, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"code":429,"message":"Rate limit exceeded for `+apiKey+`"}}`)
		})
		if result != (Result{}) {
			t.Errorf("失败时不应返回结果: %+v", result)
		}
		apiErr := requireAPIError(t, err)
		if apiErr.StatusCode != http.StatusTooManyRequests {
			t.Errorf("StatusCode = %d", apiErr.StatusCode)
		}
		if apiErr.RetryAfter != 7*time.Second {
			t.Errorf("RetryAfter = %v，期望 7s", apiErr.RetryAfter)
		}
		if apiErr.Message == "" {
			t.Error("错误消息不能为空")
		}
		if strings.Contains(apiErr.Message, apiKey) {
			t.Errorf("错误消息泄漏密钥: %q", apiErr.Message)
		}
		if !strings.Contains(apiErr.Message, "429") {
			t.Errorf("错误消息应包含 HTTP 状态: %q", apiErr.Message)
		}
	})

	t.Run("429_http_date", func(t *testing.T) {
		retryAt := time.Now().Add(10 * time.Second).UTC()
		_, err := scoreWithHandler(t, apiKey, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", retryAt.Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"code":429,"message":"slow down"}}`)
		})
		apiErr := requireAPIError(t, err)
		if apiErr.RetryAfter <= 0 {
			t.Errorf("RetryAfter = %v，期望正数", apiErr.RetryAfter)
		}
		if apiErr.RetryAfter > 10*time.Second {
			t.Errorf("RetryAfter = %v，不应超过 10s", apiErr.RetryAfter)
		}
	})

	t.Run("403_redacts_key", func(t *testing.T) {
		_, err := scoreWithHandler(t, apiKey, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"code":403,"message":"forbidden for `+apiKey+`"}}`)
		})
		apiErr := requireAPIError(t, err)
		if apiErr.StatusCode != http.StatusForbidden {
			t.Errorf("StatusCode = %d", apiErr.StatusCode)
		}
		if strings.Contains(apiErr.Message, apiKey) {
			t.Errorf("错误消息泄漏密钥: %q", apiErr.Message)
		}
	})

	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired} {
		status := status
		t.Run(fmt.Sprintf("%d", status), func(t *testing.T) {
			_, err := scoreWithHandler(t, apiKey, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				io.WriteString(w, fmt.Sprintf(`{"error":{"code":%d,"message":"blocked"}}`, status))
			})
			apiErr := requireAPIError(t, err)
			if apiErr.StatusCode != status {
				t.Errorf("StatusCode = %d，期望 %d", apiErr.StatusCode, status)
			}
		})
	}

	t.Run("non_json_body_not_leaked", func(t *testing.T) {
		_, err := scoreWithHandler(t, apiKey, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, "upstream secret-marker "+apiKey)
		})
		apiErr := requireAPIError(t, err)
		if apiErr.StatusCode != http.StatusBadGateway {
			t.Errorf("StatusCode = %d", apiErr.StatusCode)
		}
		if strings.Contains(apiErr.Message, apiKey) {
			t.Errorf("错误消息泄漏密钥: %q", apiErr.Message)
		}
		if strings.Contains(apiErr.Message, "secret-marker") || strings.Contains(apiErr.Message, "upstream") {
			t.Errorf("错误消息包含原始响应体: %q", apiErr.Message)
		}
	})
}

// TestClientHTTP200ErrorEnvelope 校验 HTTP 200 中携带的错误体同样返回 APIError。
func TestClientHTTP200ErrorEnvelope(t *testing.T) {
	const apiKey = "sk-or-secret-key"

	t.Run("uses_envelope_code", func(t *testing.T) {
		_, err := scoreWithHandler(t, apiKey, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"error":{"code":401,"message":"Invalid key `+apiKey+`"}}`)
		})
		apiErr := requireAPIError(t, err)
		if apiErr.StatusCode != http.StatusUnauthorized {
			t.Errorf("StatusCode = %d，期望 401", apiErr.StatusCode)
		}
		if strings.Contains(apiErr.Message, apiKey) {
			t.Errorf("错误消息泄漏密钥: %q", apiErr.Message)
		}
	})

	t.Run("invalid_code_falls_back", func(t *testing.T) {
		_, err := scoreWithHandler(t, apiKey, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"error":{"code":0,"message":"unexpected"}}`)
		})
		apiErr := requireAPIError(t, err)
		if apiErr.StatusCode != http.StatusBadGateway {
			t.Errorf("StatusCode = %d，期望 502", apiErr.StatusCode)
		}
	})
}

// TestClientRejectsOversizedResponse 校验响应体超过 1 MiB 时失败。
func TestClientRejectsOversizedResponse(t *testing.T) {
	_, err := scoreWithHandler(t, "sk-test", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.Repeat("a", maxResponseBytes+1))
	})
	if err == nil {
		t.Fatal("过大响应应返回错误")
	}
	if !strings.Contains(err.Error(), "限制") {
		t.Errorf("错误 = %v，期望包含大小限制提示", err)
	}
}

// TestClientTimeoutAndCancellation 校验客户端超时与 context 取消。
func TestClientTimeoutAndCancellation(t *testing.T) {
	blockingHandler := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}

	t.Run("client_timeout", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(blockingHandler))
		defer server.Close()
		client := NewClient("sk-test", DefaultModel, 50*time.Millisecond)
		client.Endpoint = server.URL
		start := time.Now()
		_, err := client.Score(context.Background(), "标题", "偏好")
		if err == nil {
			t.Fatal("超时时应返回错误")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("错误 = %v，期望 context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("超时耗时 %v，明显超过客户端超时", elapsed)
		}
	})

	t.Run("context_deadline", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(blockingHandler))
		defer server.Close()
		client := NewClient("sk-test", DefaultModel, 5*time.Second)
		client.Endpoint = server.URL
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := client.Score(ctx, "标题", "偏好")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("错误 = %v，期望 context.DeadlineExceeded", err)
		}
	})

	t.Run("pre_canceled_context", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			io.WriteString(w, validResponseJSON)
		}))
		defer server.Close()
		client := NewClient("sk-test", DefaultModel, 5*time.Second)
		client.Endpoint = server.URL
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := client.Score(ctx, "标题", "偏好")
		if !errors.Is(err, context.Canceled) {
			t.Errorf("错误 = %v，期望 context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Errorf("取消后应发出 0 次请求，实际 %d", calls.Load())
		}
	})
}

// TestClientDoesNotFollowRedirect 校验重定向被拒绝，认证头不会发往重定向目标。
func TestClientDoesNotFollowRedirect(t *testing.T) {
	var sinkHits atomic.Int32
	var sinkHadAuth atomic.Bool
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sinkHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			sinkHadAuth.Store(true)
		}
		io.WriteString(w, validResponseJSON)
	}))
	defer sink.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sink.URL, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	for _, tc := range []struct {
		name   string
		client *http.Client
	}{
		{name: "default_client"},
		{name: "injected_client", client: &http.Client{Timeout: 2 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sinkHits.Store(0)
			sinkHadAuth.Store(false)
			client := NewClient("sk-or-redirect-secret", DefaultModel, 2*time.Second)
			client.Endpoint = redirector.URL
			if tc.client != nil {
				client.HTTPClient = tc.client
			}
			_, err := client.Score(context.Background(), "标题", "偏好")
			apiErr := requireAPIError(t, err)
			if apiErr.StatusCode != http.StatusTemporaryRedirect {
				t.Errorf("StatusCode = %d，期望 307", apiErr.StatusCode)
			}
			if sinkHits.Load() != 0 {
				t.Fatalf("不应跟随重定向，目标被请求 %d 次", sinkHits.Load())
			}
			if sinkHadAuth.Load() {
				t.Error("认证头不应发往重定向目标")
			}
		})
	}
}

// TestExportedPolicyConstants 校验服务端可依赖的固定契约。
func TestExportedPolicyConstants(t *testing.T) {
	if DefaultModel != "~typesafe/jev-latest" {
		t.Errorf("DefaultModel = %q", DefaultModel)
	}
	if RulesVersion != "1" {
		t.Errorf("RulesVersion = %q", RulesVersion)
	}
	if len(Criteria) != 6 {
		t.Fatalf("Criteria 数量 = %d，期望 6", len(Criteria))
	}
	for level, criteria := range Criteria {
		if strings.TrimSpace(criteria) == "" {
			t.Errorf("第 %d 级标准不能为空", level)
		}
	}
}

// requireAPIError 断言错误是 *APIError 并返回它。
func requireAPIError(t *testing.T, err error) *APIError {
	t.Helper()
	if err == nil {
		t.Fatal("期望错误，得到 nil")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("错误类型 = %T，期望 *APIError: %v", err, err)
	}
	return apiErr
}
