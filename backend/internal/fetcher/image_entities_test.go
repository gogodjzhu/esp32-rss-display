package fetcher

import (
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// HTML 属性里的实体必须在请求图片前还原，不能把 amp; 当成参数名。
func TestImageMetadataUnescapesQueryParameters(t *testing.T) {
	for _, meta := range []string{
		`<meta property="og:image" content="%s">`,
		`<meta content="%s" property="og:image">`,
		`<meta name="twitter:image" content="%s">`,
		`<meta content="%s" name="twitter:image">`,
		`<meta itemprop="image" content="%s">`,
		`<meta content="%s" itemprop="image">`,
	} {
		t.Run(meta, func(t *testing.T) {
			var imageRequests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/article" {
					escaped := "http://" + r.Host + "/image.png?w=1600&amp;h=900&#38;fit=fill"
					fmt.Fprintf(w, meta, escaped)
					return
				}
				imageRequests.Add(1)
				if r.URL.RawQuery != "w=1600&h=900&fit=fill" {
					http.Error(w, "非法图片参数", 400)
					return
				}
				w.Header().Set("Content-Type", "image/png")
				png.Encode(w, image.NewRGBA(image.Rect(0, 0, 8, 8)))
			}))
			defer srv.Close()
			got := extractFromWebPage(context.Background(), srv.URL+"/article")
			if got != srv.URL+"/image.png?w=1600&h=900&fit=fill" {
				t.Fatalf("图片链接未还原: %s", got)
			}
			if _, err := downloadAndResize(context.Background(), got, 320, 240, true); err != nil {
				t.Fatalf("图片请求失败: %v", err)
			}
			if imageRequests.Load() != 1 {
				t.Fatal("图片未下载")
			}
		})
	}
}

func TestITunesImageUnescapesQueryParameters(t *testing.T) {
	got := extractFromITunes(`<itunes:image href="https://example.com/image.png?w=320&amp;h=240"/>`)
	if !strings.Contains(got, "&h=240") || strings.Contains(got, "&amp;") {
		t.Fatalf("实体未还原: %s", got)
	}
}
