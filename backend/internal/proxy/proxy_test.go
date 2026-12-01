package proxy

// 代理行为测试：配置校验、WS 端点映射、资产上传、任务全链路端到端
// （hello→welcome→task→进度→result→ack 清理）、重复任务拦截、断线重连补报。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/config"
)

const testToken = "proxy-test-token"

func TestRunRejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.ProxyConfig
	}{
		{"nil 配置", nil},
		{"空 ID", &config.ProxyConfig{ID: "", Token: testToken}},
		{"空 token", &config.ProxyConfig{ID: "p1", Token: ""}},
		{"空白 token", &config.ProxyConfig{ID: "p1", Token: "   "}},
	}
	for _, c := range cases {
		if err := Run(context.Background(), c.cfg); err == nil {
			t.Fatalf("%s 应拒绝启动", c.name)
		}
	}
}

func TestWSEndpoint(t *testing.T) {
	cases := map[string]string{
		"http://srv.example.com":      "ws://srv.example.com/openapi/v1/proxy/ws",
		"https://srv.example.com/":    "wss://srv.example.com/openapi/v1/proxy/ws",
		"http://srv.example.com/base": "ws://srv.example.com/base/openapi/v1/proxy/ws",
	}
	for in, want := range cases {
		got, err := wsEndpoint(in)
		if err != nil || got != want {
			t.Fatalf("wsEndpoint(%s) = %s, %v; want %s", in, got, err, want)
		}
	}
	if _, err := wsEndpoint("ftp://srv.example.com"); err == nil {
		t.Fatal("非 http/https 协议应报错")
	}
}

func TestUploadAssetHeadersAndReply(t *testing.T) {
	var gotTaskID, gotLease, gotAuth, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTaskID = r.Header.Get("X-Task-ID")
		gotLease = r.Header.Get("X-Task-Lease")
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(protocol.AssetReply{Asset: hex.EncodeToString(sum[:])})
	}))
	defer srv.Close()

	jpeg := []byte("jpeg-data")
	asset, err := uploadAsset(context.Background(), srv.Client(), srv.URL, testToken, "t1", "lease-1", jpeg)
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	sum := sha256.Sum256(jpeg)
	if asset != hex.EncodeToString(sum[:]) {
		t.Fatalf("资产标识应为完整 sha256 hex, got %s", asset)
	}
	if gotTaskID != "t1" || gotLease != "lease-1" || gotAuth != "Bearer "+testToken {
		t.Fatalf("请求头不符: task=%s lease=%s auth=%s", gotTaskID, gotLease, gotAuth)
	}
	if !strings.HasPrefix(gotCT, "image/jpeg") {
		t.Fatalf("Content-Type 应为 image/jpeg, got %s", gotCT)
	}
}

func TestUploadAssetStatusClasses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Task-Lease") {
		case "gone":
			w.WriteHeader(http.StatusGone)
		case "conflict":
			w.WriteHeader(http.StatusConflict)
		case "auth":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	client := srv.Client()

	if _, err := uploadAsset(context.Background(), client, srv.URL, testToken, "t", "gone", []byte("x")); !isTerminalUpload(err) {
		t.Fatalf("410 应判定为任务终止: %v", err)
	}
	if _, err := uploadAsset(context.Background(), client, srv.URL, testToken, "t", "conflict", []byte("x")); !isTerminalUpload(err) {
		t.Fatalf("409 应判定为任务终止: %v", err)
	}
	if _, err := uploadAsset(context.Background(), client, srv.URL, testToken, "t", "auth", []byte("x")); !isAuthUpload(err) {
		t.Fatalf("401 应判定为认证失败: %v", err)
	}
	if _, err := uploadAsset(context.Background(), client, srv.URL, testToken, "t", "other", []byte("x")); err == nil || isTerminalUpload(err) || isAuthUpload(err) {
		t.Fatalf("500 应为普通可重试错误: %v", err)
	}
}

func isTerminalUpload(err error) bool {
	var uerr *uploadError
	if e, ok := err.(*uploadError); ok {
		_ = uerr
		return e.Terminal
	}
	return false
}

func isAuthUpload(err error) bool {
	if e, ok := err.(*uploadError); ok {
		return e.Auth
	}
	return false
}

func TestProxyContextCancelExitsQuickly(t *testing.T) {
	// 服务器不响应握手，模拟断网场景，cancel 后 Run 应迅速退出。
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	defer srv.Close()
	defer close(block)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, &config.ProxyConfig{
			ServerURL: srv.URL, ID: "p1", Token: testToken,
			Concurrency: 2, StateDir: t.TempDir(),
		})
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancel 后 Run 应返回上下文错误")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel 后 Run 未在 5 秒内退出")
	}
}

// fakeProxyServer 模拟服务器：WS 握手 + 资产上传 + RSS 内容。
type fakeProxyServer struct {
	srv      *httptest.Server
	connCh   chan *websocket.Conn
	feedHits int
	assets   map[string][]byte // 远端资产标识 -> 上传的原始字节
}

func newFakeProxyServer(t *testing.T, rss func(self string) string) *fakeProxyServer {
	t.Helper()
	f := &fakeProxyServer{
		connCh: make(chan *websocket.Conn, 1),
		assets: map[string][]byte{},
	}
	mux := http.NewServeMux()
	upgrader := websocket.Upgrader{}

	mux.HandleFunc("/openapi/v1/proxy/ws", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetReadLimit(protocol.MaxMessageBytes)

		// 读取握手 hello
		var hello protocol.Message
		if err := conn.ReadJSON(&hello); err != nil {
			return
		}
		if hello.Type != "hello" || hello.ProxyID == "" || hello.Capacity <= 0 {
			t.Errorf("hello 消息不符: %+v", hello)
			return
		}
		if err := conn.WriteJSON(protocol.Message{Version: protocol.Version, Type: "welcome"}); err != nil {
			return
		}
		f.connCh <- conn
		// 之后的收发由测试直接操作 conn
		select {}
	})

	mux.HandleFunc("/openapi/v1/assets", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Task-ID") == "" || r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		asset := hex.EncodeToString(sum[:])
		f.assets[asset] = body
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(protocol.AssetReply{Asset: asset})
	})

	mux.HandleFunc("/feed", func(w http.ResponseWriter, r *http.Request) {
		f.feedHits++
		w.Header().Set("ETag", `"feed-v1"`)
		items := rss("http://" + r.Host)
		w.Write([]byte(fmt.Sprintf(`<?xml version="1.0"?>
<rss version="2.0"><channel><title>测试源</title><description>代理测试</description>
%s
</channel></rss>`, items)))
	})

	// 条目配图与文章页（无图条目的 7 级提取会请求文章页）。
	// 图片响应延迟 100ms，保证端到端测试里任务执行期间至少发出一次进度。
	mux.HandleFunc("/img.png", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.Header().Set("Content-Type", "image/png")
		w.Write(makeFakePNG(t))
	})
	mux.HandleFunc("/item/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})

	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// runFakeProxy 以测试配置启动 Run，并等待其连上伪服务器。
func runFakeProxy(t *testing.T, f *fakeProxyServer, stateDir string) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_ = Run(ctx, &config.ProxyConfig{
			ServerURL:   f.srv.URL,
			ID:          "test-proxy",
			Token:       testToken,
			Concurrency: 2,
			StateDir:    stateDir,
			MaxCacheMB:  16,
		})
	}()
	t.Cleanup(cancel)
	return cancel
}

// readUntilResult 读取消息直到收到 result 类型，其他类型按类型收集。
func readUntilResult(t *testing.T, conn *websocket.Conn, timeout time.Duration) (*protocol.Result, []protocol.Message) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	conn.SetReadDeadline(deadline)
	var others []protocol.Message
	for {
		var msg protocol.Message
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("读取消息失败（已收 %d 条）: %v", len(others), err)
		}
		if msg.Type == "result" && msg.Result != nil {
			return msg.Result, others
		}
		others = append(others, msg)
		if time.Now().After(deadline) {
			t.Fatal("等待 result 超时")
		}
	}
}

func TestProxyEndToEnd(t *testing.T) {
	f := newFakeProxyServer(t, func(self string) string {
		return "<item><title>标题一</title><link>" + self + "/item/a</link>" +
			`<enclosure url="` + self + `/img.png" type="image/png" length="1"/>` + "</item>" +
			"<item><title>标题二</title><link>" + self + "/item/b</link></item>"
	})
	stateDir := t.TempDir()
	runFakeProxy(t, f, stateDir)

	// 等待代理完成握手并接管连接
	var conn *websocket.Conn
	select {
	case conn = <-f.connCh:
	case <-time.After(5 * time.Second):
		t.Fatal("代理未在期限内完成握手")
	}

	task := protocol.Task{
		ID:                "task-1",
		Kind:              "fetch",
		URL:               f.srv.URL + "/feed",
		Lease:             "lease-1",
		Deadline:          time.Now().Add(30 * time.Second),
		ImageWidth:        320,
		ImageHeight:       240,
		ImageResizeFilter: "catmullrom",
	}
	if err := conn.WriteJSON(protocol.Message{Version: protocol.Version, Type: "task", Task: &task}); err != nil {
		t.Fatalf("下发任务失败: %v", err)
	}

	result, others := readUntilResult(t, conn, 15*time.Second)
	hasProgress := false
	for _, m := range others {
		if m.Type == "progress" && m.TaskID == "task-1" && m.Lease == "lease-1" {
			hasProgress = true
		}
	}
	if !hasProgress {
		t.Fatalf("任务执行期间应收到进度上报, got %+v；result=%+v", others, result)
	}
	if result.ID == "" || result.TaskID != "task-1" {
		t.Fatalf("结果标识不符: %+v", result)
	}
	if len(result.Items) != 2 {
		t.Fatalf("应有 2 条条目: %+v", result.Items)
	}
	// 条目一的资产应为远端 sha256 标识且能对应上传内容
	asset := result.Items[0].Asset
	if len(asset) != 64 {
		t.Fatalf("资产标识应为完整 sha256, got %s", asset)
	}
	body, ok := f.assets[asset]
	if !ok {
		t.Fatal("条目一资产应已上传到服务器")
	}
	if !isJPEG(body) {
		t.Fatal("上传的资产应为有效 JPEG")
	}
	if result.Items[1].Asset != "" {
		t.Fatal("无图条目资产应为空")
	}

	// 结果未确认时重复下发同一任务：不得重复抓取，直接重发同一结果
	before := f.feedHits
	if err := conn.WriteJSON(protocol.Message{Version: protocol.Version, Type: "task", Task: &task}); err != nil {
		t.Fatalf("重发任务失败: %v", err)
	}
	res2, _ := readUntilResult(t, conn, 10*time.Second)
	if res2.ID != result.ID {
		t.Fatalf("重复任务应重发同一结果 ID: %s vs %s", res2.ID, result.ID)
	}
	if f.feedHits != before {
		t.Fatal("重复任务不应再次抓取订阅源")
	}

	// ack accepted 后缓存应被清理
	if err := conn.WriteJSON(protocol.Message{Version: protocol.Version, Type: "ack", Ack: &protocol.Ack{
		ResultID: result.ID, TaskID: "task-1", Accepted: true,
	}}); err != nil {
		t.Fatalf("发送 ack 失败: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool {
		return len(pendingJSONs(t, stateDir)) == 0
	})
}

func TestProxyReconnectResendsPending(t *testing.T) {
	// 直接验证补报逻辑：带未上传资产的记录在连接后完成上传并重发。
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/assets") {
			body, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(body)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(protocol.AssetReply{Asset: hex.EncodeToString(sum[:])})
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	cache, err := OpenCache(t.TempDir(), 16)
	if err != nil {
		t.Fatalf("打开缓存失败: %v", err)
	}
	res := &protocol.Result{
		ID:     "res-1",
		TaskID: "task-1",
		Lease:  "lease-1",
		Items:  []protocol.Item{{Title: "标题", URL: "http://example.com/a", Asset: "hash1"}},
	}
	if _, err := cache.Add(res, map[string][]byte{"hash1": encodeFakeJPEG(t)}); err != nil {
		t.Fatalf("写入记录失败: %v", err)
	}

	readDone := make(chan struct{})

	// 建立一条到伪服务器的连接并交给 holder
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var msg protocol.Message
		for {
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if msg.Type != "progress" {
				break
			}
		}
		if msg.Type != "result" || msg.Result == nil {
			t.Errorf("补报应发送 result 消息: %+v", msg)
			return
		}
		if len(msg.Result.Items) != 1 || len(msg.Result.Items[0].Asset) != 64 {
			t.Errorf("补报结果的资产应替换为远端标识: %+v", msg.Result.Items)
		}
		close(readDone)
	}))
	defer srv.Close()

	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer clientConn.Close()

	holder := &connHolder{}
	holder.set(clientConn)
	flushPending(context.Background(), holder, cache, http.DefaultClient, testToken, upstream.URL)

	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("补报未在期限内完成")
	}
}

func pendingJSONs(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "pending"))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	return names
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

// makeFakePNG 生成 800x200 的真实 PNG，供代理抓取后裁剪缩放。
func makeFakePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 800, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 800; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 64, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// encodeFakeJPEG 生成一张真实 JPEG 作为待上报的本地资产。
func encodeFakeJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 320, 240))
	for y := 0; y < 240; y++ {
		for x := 0; x < 320; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: 128, B: 64, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// isJPEG 校验数据是否为可解码的 JPEG。
func isJPEG(data []byte) bool {
	_, format, err := image.Decode(bytes.NewReader(data))
	return err == nil && format == "jpeg"
}
