// 图片提取与加工：沿用原 server/rss/worker.go 的 7 级图片提取链与
// 居中裁剪缩放逻辑，改为纯函数实现并加上像素/大小限制。
package fetcher

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	stdhtml "html"
	"image"
	"image/jpeg"
	_ "image/png" // 注册 PNG 解码器，RSS 图片常见格式
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"

	"github.com/mmcdole/gofeed"
	ext "github.com/mmcdole/gofeed/extensions"
	"golang.org/x/image/draw"
	"golang.org/x/net/html"

	"github.com/esp32-rss-display/backend/internal/protocol"
)

// contentHash 以完整 sha256 hex 作为资产标识，与服务器存储语义一致。
func contentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// downloadAndResize 下载原始图片，居中裁剪到目标比例后缩放，编码为
// 不超过 protocol.MaxAssetBytes 的 JPEG 返回。任何一步失败都返回错误，
// 由调用方决定降级为无图条目。
func downloadAndResize(ctx context.Context, imageURL string, width, height int, useCatmullRom bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, err
	}
	// 部分图站会校验 UA/Referer，补上后能救回一批 403 条目
	req.Header.Set("User-Agent", imageUserAgent)
	req.Header.Set("Referer", imageURL)

	resp, err := imageHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	// 先限量读入内存，再做像素校验，避免畸形大图直接解码爆内存。
	body, err := io.ReadAll(io.LimitReader(resp.Body, imageMaxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > imageMaxBody {
		return nil, fmt.Errorf("图片超过 %d MB 上限", imageMaxBody>>20)
	}

	cfg, _, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if cfg.Width*cfg.Height > maxImagePixels {
		return nil, fmt.Errorf("图片像素 %dx%d 超过上限", cfg.Width, cfg.Height)
	}

	src, format, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if format != "jpeg" && format != "png" {
		return nil, fmt.Errorf("不支持的图片格式 %s", format)
	}

	resized := resizeCenterCrop(src, width, height, useCatmullRom)
	return encodeJPEG(resized)
}

// encodeJPEG 保持任务规定的尺寸，仅逐级降低质量以满足上传限制。
func encodeJPEG(img image.Image) ([]byte, error) {
	for quality := 80; quality >= 20; quality -= 10 {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil, err
		}
		if buf.Len() <= protocol.MaxAssetBytes {
			return buf.Bytes(), nil
		}
	}
	return nil, errors.New("JPEG 编码后仍超过资产大小上限")
}

// resizeCenterCrop 按目标宽高比居中裁剪后缩放到目标尺寸，避免比例失真。
func resizeCenterCrop(src image.Image, width, height int, useCatmullRom bool) image.Image {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dstBounds := image.Rect(0, 0, width, height)
	dst := image.NewRGBA(dstBounds)
	if srcW == 0 || srcH == 0 {
		return dst
	}

	srcAR := float64(srcW) / float64(srcH)
	dstAR := float64(width) / float64(height)

	crop := b
	if srcAR > dstAR {
		cropW := int(float64(srcH) * dstAR)
		if cropW > srcW {
			cropW = srcW
		}
		x0 := b.Min.X + (srcW-cropW)/2
		crop = image.Rect(x0, b.Min.Y, x0+cropW, b.Max.Y)
	} else if srcAR < dstAR {
		cropH := int(float64(srcW) / dstAR)
		if cropH > srcH {
			cropH = srcH
		}
		y0 := b.Min.Y + (srcH-cropH)/2
		crop = image.Rect(b.Min.X, y0, b.Max.X, y0+cropH)
	}

	if useCatmullRom {
		draw.CatmullRom.Scale(dst, dstBounds, src, crop, draw.Over, nil)
	} else {
		draw.NearestNeighbor.Scale(dst, dstBounds, src, crop, draw.Over, nil)
	}
	return dst
}

// extractImage 按七级优先级提取条目配图 URL。
func extractImage(ctx context.Context, item *gofeed.Item) string {
	if item == nil {
		return ""
	}

	// Stage 1: <media:thumbnail> — BBC、Yahoo 等主流媒体常用
	if imgURL := extractFromMediaThumbnail(item); imgURL != "" {
		return imgURL
	}

	// Stage 2: <media:content url="..." medium="image">
	if imgURL := extractFromMediaContent(item); imgURL != "" {
		return imgURL
	}

	// Stage 3: gofeed 原生 item.Image 字段
	if item.Image != nil && isValidImageURL(item.Image.URL) {
		return item.Image.URL
	}

	// Stage 4: RSS <enclosure type="image/...">
	for _, enc := range item.Enclosures {
		if strings.HasPrefix(enc.Type, "image/") && isValidImageURL(enc.URL) {
			return enc.URL
		}
	}

	// Stage 5: 正文/描述 HTML 中的 <img src>
	content := item.Content
	if content == "" {
		content = item.Description
	}
	if imgURL := extractImgFromHTML(content); imgURL != "" {
		return imgURL
	}

	// Stage 6: iTunes 风格 <itunes:image href="...">
	if imgURL := extractFromITunes(content); imgURL != "" {
		return imgURL
	}

	// Stage 7: 抓取文章页找 og:image / twitter:image
	if item.Link != "" {
		if imgURL := extractFromWebPage(ctx, item.Link); imgURL != "" {
			return imgURL
		}
	}

	log.Printf("[fetcher] 条目未找到配图: %s", item.Link)
	return ""
}

// extractFromMediaThumbnail 处理 <media:thumbnail url="...">，多张时取面积最大者。
func extractFromMediaThumbnail(item *gofeed.Item) string {
	thumbnails, ok := mediaExt(item, "thumbnail")
	if !ok {
		return ""
	}
	best := ""
	bestArea := 0
	for _, t := range thumbnails {
		u := t.Attrs["url"]
		if !isValidImageURL(u) {
			continue
		}
		area := parseIntAttr(t.Attrs["width"]) * parseIntAttr(t.Attrs["height"])
		if area > bestArea || best == "" {
			best = u
			bestArea = area
		}
	}
	return best
}

// extractFromMediaContent 处理 <media:content url="..." medium="image">。
func extractFromMediaContent(item *gofeed.Item) string {
	contents, ok := mediaExt(item, "content")
	if !ok {
		return ""
	}
	best := ""
	bestArea := 0
	for _, c := range contents {
		medium := c.Attrs["medium"]
		typ := c.Attrs["type"]
		// medium="image" 或 type 以 image/ 开头都接受
		if medium != "image" && !strings.HasPrefix(typ, "image/") {
			continue
		}
		u := c.Attrs["url"]
		if !isValidImageURL(u) {
			continue
		}
		area := parseIntAttr(c.Attrs["width"]) * parseIntAttr(c.Attrs["height"])
		if area > bestArea || best == "" {
			best = u
			bestArea = area
		}
	}
	return best
}

// mediaExt 取条目 media 命名空间下指定标签的扩展列表。
func mediaExt(item *gofeed.Item, name string) ([]ext.Extension, bool) {
	if item.Extensions == nil {
		return nil, false
	}
	mediaNS, ok := item.Extensions["media"]
	if !ok {
		return nil, false
	}
	exts, ok := mediaNS[name]
	return exts, ok
}

// parseIntAttr 把字符串属性值解析为 int，非法输入返回 0。
func parseIntAttr(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// extractFromITunes 从内容中匹配 <itunes:image href="...">。
func extractFromITunes(content string) string {
	if content == "" {
		return ""
	}
	pattern := regexp.MustCompile(`<itunes:image[^>]+href=["']([^"']+)["']`)
	if matches := pattern.FindStringSubmatch(content); len(matches) > 1 {
		return stdhtml.UnescapeString(matches[1])
	}
	return ""
}

// extractImgFromHTML 用 tokenizer 找正文里第一个可用的 <img>，
// 兼容 data-src/data-original/data-lazy-src 等懒加载属性。
func extractImgFromHTML(htmlContent string) string {
	if htmlContent == "" {
		return ""
	}
	tokenizer := html.NewTokenizer(strings.NewReader(htmlContent))
	for {
		token := tokenizer.Next()
		if token == html.ErrorToken {
			break
		}
		if token != html.StartTagToken && token != html.SelfClosingTagToken {
			continue
		}
		t := tokenizer.Token()
		if t.Data != "img" {
			continue
		}
		for _, attr := range t.Attr {
			switch attr.Key {
			case "src", "data-src", "data-original", "data-lazy-src":
				if isValidImageURL(attr.Val) {
					return attr.Val
				}
			}
		}
	}
	return ""
}

// isValidImageURL 仅接受带 host 的 http/https 图片链接，并排除解码器
// 无法处理或不适于展示的格式（动图 gif、矢量 svg）。
func isValidImageURL(rawURL string) bool {
	if rawURL == "" {
		return false
	}
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return false
	}
	// 只检查 '?' 之前的路径部分，避免误判 "?format=webp" 这类查询参数
	path := rawURL
	if idx := strings.IndexByte(rawURL, '?'); idx != -1 {
		path = rawURL[:idx]
	}
	lower := strings.ToLower(path)
	if strings.HasSuffix(lower, ".gif") || strings.HasSuffix(lower, ".svg") {
		return false
	}
	return true
}

var (
	ogImagePattern   = regexp.MustCompile(`(?i)<meta[^>]+property=["']og:image["'][^>]+content=["']([^"']+)["']`)
	ogImagePattern2  = regexp.MustCompile(`(?i)<meta[^>]+content=["']([^"']+)["'][^>]+property=["']og:image["']`)
	twitterImagePat  = regexp.MustCompile(`(?i)<meta[^>]+name=["']twitter:image["'][^>]+content=["']([^"']+)["']`)
	twitterImagePat2 = regexp.MustCompile(`(?i)<meta[^>]+content=["']([^"']+)["'][^>]+name=["']twitter:image["']`)
	itemPropPattern  = regexp.MustCompile(`(?i)<meta[^>]+itemprop=["']image["'][^>]+content=["']([^"']+)["']`)
	itemPropPattern2 = regexp.MustCompile(`(?i)<meta[^>]+content=["']([^"']+)["'][^>]+itemprop=["']image["']`)
)

// extractFromWebPage 抓取文章页前 50KB，从 meta 标签或 <img> 提取配图。
func extractFromWebPage(ctx context.Context, url string) string {
	if url == "" {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", imageUserAgent)

	resp, err := feedHTTPClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return ""
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 50000))
	if err != nil {
		return ""
	}
	htmlContent := string(body)

	for _, pattern := range []*regexp.Regexp{
		ogImagePattern, ogImagePattern2,
		twitterImagePat, twitterImagePat2,
		itemPropPattern, itemPropPattern2,
	} {
		if matches := pattern.FindStringSubmatch(htmlContent); len(matches) > 1 {
			if isValidImageURL(matches[1]) {
				return stdhtml.UnescapeString(matches[1])
			}
		}
	}
	return extractImgFromHTML(htmlContent)
}
