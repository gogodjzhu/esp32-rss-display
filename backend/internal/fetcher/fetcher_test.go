package fetcher

// Fetch 主流程测试：条目抓取、条件请求 304、已知条目跳过、MaxAge 过滤、
// 截断时不保存条件请求头、预览与补图。

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
)

// makeTestPNG 生成指定尺寸的纯色渐变 PNG。
func makeTestPNG(w, h int) []byte {
	src := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			src.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 64, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, src); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// rssItem 构造一个 RSS <item> 片段。
func rssItem(title, link, pubDate, enclosure string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<item><title>%s</title><link>%s</link>", title, link)
	if pubDate != "" {
		fmt.Fprintf(&b, "<pubDate>%s</pubDate>", pubDate)
	}
	if enclosure != "" {
		fmt.Fprintf(&b, `<enclosure url="%s" type="image/png" length="100"/>`, enclosure)
	}
	b.WriteString("</item>")
	return b.String()
}

const rssTemplate = `<?xml version="1.0"?>
<rss version="2.0"><channel>
<title>测试源</title>
<description>%s</description>
%s
</channel></rss>`

func rfc1123(t time.Time) string {
	return t.UTC().Format(http.TimeFormat)
}

// newFeedServer 起一个同时提供 RSS 与图片的测试服务器；itemsFn 在每次
// 请求时求值，使 RSS 内容可以引用服务器自身的地址。
func newFeedServer(t *testing.T, itemsFn func() string, description string, etag string, hits *map[string]int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/feed", func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			(*hits)["/feed"]++
		}
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, rssTemplate, description, itemsFn())
	})
	mux.HandleFunc("/img1.png", func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			(*hits)["/img1.png"]++
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(makeTestPNG(800, 200))
	})
	mux.HandleFunc("/img2.png", func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			(*hits)["/img2.png"]++
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(makeTestPNG(400, 200))
	})
	return httptest.NewServer(mux)
}

func baseFetchTask(url string) *protocol.Task {
	return &protocol.Task{
		ID:                "t1",
		Kind:              "fetch",
		URL:               url,
		Lease:             "lease-1",
		Deadline:          time.Now().Add(30 * time.Second),
		ImageWidth:        320,
		ImageHeight:       240,
		ImageResizeFilter: "catmullrom",
	}
}

func TestFetchFeedBasic(t *testing.T) {
	now := time.Now()
	var srv *httptest.Server
	srv = newFeedServer(t, func() string {
		return rssItem("条目一", srv.URL+"/item/a", rfc1123(now.Add(-1*time.Hour)), srv.URL+"/img1.png") +
			rssItem("条目二", srv.URL+"/item/b", rfc1123(now.Add(-2*time.Hour)), "")
	}, "", `"v1"`, nil)
	defer srv.Close()

	result, images, err := Fetch(context.Background(), baseFetchTask(srv.URL+"/feed"))
	if err != nil {
		t.Fatalf("Fetch 返回错误: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("结果带错误: %s", result.Error)
	}
	if len(result.Items) != 2 {
		t.Fatalf("应有 2 条条目, got %d", len(result.Items))
	}
	if result.Items[0].Asset == "" {
		t.Fatal("条目一应带图片资产")
	}
	if result.Items[1].Asset != "" {
		t.Fatal("条目二无图，资产应为空")
	}
	if result.TaskID != "t1" || result.Lease != "lease-1" {
		t.Fatalf("TaskID/Lease 未回填: %s/%s", result.TaskID, result.Lease)
	}
	data, ok := images[result.Items[0].Asset]
	if !ok {
		t.Fatal("images map 缺少条目一的本地 JPEG")
	}
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil || format != "jpeg" {
		t.Fatalf("本地资产应为可解码 JPEG: %v %s", err, format)
	}
	if size := img.Bounds().Size(); size.X != 320 || size.Y != 240 {
		t.Fatalf("裁剪缩放后应为 320x240, got %v", size)
	}
	if result.ETag != `"v1"` || result.LastModified != "Mon, 02 Jan 2006 15:04:05 GMT" {
		t.Fatalf("条件请求头未回传: etag=%s lm=%s", result.ETag, result.LastModified)
	}
}

func TestFetchFeedNotModified(t *testing.T) {
	var srv *httptest.Server
	srv = newFeedServer(t, func() string {
		return rssItem("旧条目", srv.URL+"/item/a", rfc1123(time.Now().Add(-time.Hour)), "")
	}, "", `"v1"`, nil)
	defer srv.Close()

	task := baseFetchTask(srv.URL + "/feed")
	task.ETag = `"v1"`
	result, images, err := Fetch(context.Background(), task)
	if err != nil {
		t.Fatalf("Fetch 返回错误: %v", err)
	}
	if !result.NotModified || len(result.Items) != 0 || len(images) != 0 {
		t.Fatalf("应返回 304 空结果: nm=%v items=%d images=%d", result.NotModified, len(result.Items), len(images))
	}
	if result.ETag != `"v1"` {
		t.Fatalf("304 时应原样回传 ETag, got %q", result.ETag)
	}
}

func TestFetchFeedSkipsKnownURLs(t *testing.T) {
	now := time.Now()
	hits := map[string]int{}
	var srv *httptest.Server
	srv = newFeedServer(t, func() string {
		return rssItem("条目一", srv.URL+"/item/a", rfc1123(now.Add(-1*time.Hour)), srv.URL+"/img1.png") +
			rssItem("条目二", srv.URL+"/item/b", rfc1123(now.Add(-1*time.Hour)), srv.URL+"/img2.png")
	}, "", `"v1"`, &hits)
	defer srv.Close()

	task := baseFetchTask(srv.URL + "/feed")
	task.KnownURLs = []string{srv.URL + "/item/a"}
	result, _, err := Fetch(context.Background(), task)
	if err != nil {
		t.Fatalf("Fetch 返回错误: %v", err)
	}
	if len(result.Items) != 1 || result.Items[0].URL != srv.URL+"/item/b" {
		t.Fatalf("已知条目应被跳过: %+v", result.Items)
	}
	if hits["/img1.png"] != 0 {
		t.Fatal("已知条目的图片不应被下载")
	}
	if hits["/img2.png"] != 1 {
		t.Fatalf("未知条目的图片应下载一次, got %d", hits["/img2.png"])
	}
}

func TestFetchFeedMaxAgeFilters(t *testing.T) {
	now := time.Now()
	var srv *httptest.Server
	srv = newFeedServer(t, func() string {
		return rssItem("太旧", srv.URL+"/item/old", rfc1123(now.Add(-10*time.Hour)), "") +
			rssItem("新鲜", srv.URL+"/item/new", rfc1123(now.Add(-1*time.Hour)), "")
	}, "", `"v1"`, nil)
	defer srv.Close()

	task := baseFetchTask(srv.URL + "/feed")
	task.MaxAgeHours = 5
	result, _, err := Fetch(context.Background(), task)
	if err != nil {
		t.Fatalf("Fetch 返回错误: %v", err)
	}
	if len(result.Items) != 1 || result.Items[0].URL != srv.URL+"/item/new" {
		t.Fatalf("超龄条目应被过滤: %+v", result.Items)
	}
}

func TestFetchFeedTruncationLeavesConditionalEmpty(t *testing.T) {
	// 超过 protocol.MaxItems(100) 条时按截断处理：条目只回传 100 条，
	// 条件请求头必须留空，否则下次轮询 304 会漏掉未处理的条目。
	var srv *httptest.Server
	srv = newFeedServer(t, func() string {
		var b strings.Builder
		for i := 0; i < 105; i++ {
			fmt.Fprintf(&b, "%s", rssItem(fmt.Sprintf("条目%d", i), fmt.Sprintf("%s/item/%d", srv.URL, i), "", ""))
		}
		return b.String()
	}, "", `"v1"`, nil)
	defer srv.Close()

	task := baseFetchTask(srv.URL + "/feed")
	result, _, err := Fetch(context.Background(), task)
	if err != nil {
		t.Fatalf("Fetch 返回错误: %v", err)
	}
	if len(result.Items) != protocol.MaxItems {
		t.Fatalf("截断后应保留 %d 条, got %d", protocol.MaxItems, len(result.Items))
	}
	if result.ETag != "" || result.LastModified != "" {
		t.Fatalf("截断时条件请求头必须留空: etag=%q lm=%q", result.ETag, result.LastModified)
	}
}

func TestFetchPreview(t *testing.T) {
	var srv *httptest.Server
	srv = newFeedServer(t, func() string {
		var b strings.Builder
		for i := 0; i < 12; i++ {
			b.WriteString(rssItem(fmt.Sprintf("条目%d", i), fmt.Sprintf("%s/item/%d", srv.URL, i), "", ""))
		}
		return b.String()
	}, strings.Repeat("描", 800), `"v1"`, nil)
	defer srv.Close()

	task := baseFetchTask(srv.URL + "/feed")
	task.Kind = "preview"
	result, images, err := Fetch(context.Background(), task)
	if err != nil {
		t.Fatalf("Fetch 返回错误: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("结果带错误: %s", result.Error)
	}
	if len(images) != 0 || len(result.Items) != 0 {
		t.Fatal("preview 不应抓图或产生条目")
	}
	p := result.Preview
	if p == nil {
		t.Fatal("preview 结果缺失")
	}
	if p.Title != "测试源" || p.URL != task.URL {
		t.Fatalf("预览标题/URL 不符: %s %s", p.Title, p.URL)
	}
	if got := len([]rune(p.Description)); got != 500 {
		t.Fatalf("描述应截断到 500 字, got %d", got)
	}
	if len(p.Items) != 10 {
		t.Fatalf("样例最多 10 条, got %d", len(p.Items))
	}
	if p.ItemCount != 12 {
		t.Fatalf("ItemCount 应为源条目总数 12, got %d", p.ItemCount)
	}
}

func TestFetchBackfill(t *testing.T) {
	srv := newFeedServer(t, func() string { return "" }, "", "", nil)
	defer srv.Close()

	task := baseFetchTask(srv.URL + "/feed")
	task.Kind = "backfill"
	task.Backfill = []protocol.ImageRequest{
		{ItemID: 7, URL: srv.URL + "/img1.png"},
		{ItemID: 9, URL: "ftp://example.com/bad"},
	}
	result, images, err := Fetch(context.Background(), task)
	if err != nil {
		t.Fatalf("Fetch 返回错误: %v", err)
	}
	if len(result.Images) != 1 || result.Images[0].ItemID != 7 {
		t.Fatalf("应只有一条成功补图: %+v", result.Images)
	}
	data, ok := images[result.Images[0].Asset]
	if !ok || len(data) == 0 {
		t.Fatal("补图资产应存在于 images map")
	}
	if result.ImageFailures != 1 {
		t.Fatalf("失败计数应为 1, got %d", result.ImageFailures)
	}
}

func TestFetchFeedInvalidURL(t *testing.T) {
	task := baseFetchTask("ftp://example.com/feed")
	result, _, err := Fetch(context.Background(), task)
	if err != nil {
		t.Fatalf("Fetch 不应返回 error, 而是把错误放进结果: %v", err)
	}
	if result.Error == "" {
		t.Fatal("非法 URL 应产生 Result.Error")
	}
}

func TestValidateAndExtractHelpers(t *testing.T) {
	if err := validateHTTPURL("https://example.com/a"); err != nil {
		t.Fatalf("合法 URL 不应报错: %v", err)
	}
	for _, bad := range []string{"", "ftp://a/b", "http:///nohost", "example.com/a"} {
		if validateHTTPURL(bad) == nil {
			t.Fatalf("%q 应判定非法", bad)
		}
	}
	if !isValidImageURL("http://a/b.png?format=webp") {
		t.Fatal("带查询参数的图片 URL 应合法")
	}
	if isValidImageURL("http://a/b.gif") || isValidImageURL("https://a/c.svg") {
		t.Fatal("gif/svg 应被拒绝")
	}
	html := `<div><img data-lazy-src="http://a/lazy.png" src="http://a/x.gif"></div>`
	if got := extractImgFromHTML(html); got != "http://a/lazy.png" {
		t.Fatalf("应取第一个合法 img, got %s", got)
	}
	if got := extractImgFromHTML(`<meta property="og:image" content="http://a/og.png">`); got != "" {
		t.Fatalf("extractImgFromHTML 不应匹配 meta, got %s", got)
	}
}
