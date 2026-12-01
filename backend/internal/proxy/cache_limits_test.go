package proxy

import (
	"testing"

	"github.com/esp32-rss-display/backend/internal/protocol"
)

func TestCacheCountsSharedAssetsOnceAndRejectsOversizedRecord(t *testing.T) {
	cache, err := OpenCache(t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two"} {
		if _, err := cache.Add(testResult(id), map[string][]byte{"hash1": bytes1(600 << 10)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(cache.All()) != 2 || cache.totalBytes > cache.maxBytes {
		t.Fatalf("共享资产被重复计费或越界 count=%d bytes=%d", len(cache.All()), cache.totalBytes)
	}
	oversized := &protocol.Result{ID: "too-large", TaskID: "large", Items: []protocol.Item{{Asset: "large"}}}
	if _, err := cache.Add(oversized, map[string][]byte{"large": bytes1(2 << 20)}); err == nil {
		t.Fatal("超大单条记录未拒绝")
	}
	if len(cache.All()) != 2 {
		t.Fatal("超大结果不应淘汰原有待确认结果")
	}
	cache.Remove("one")
	cache.Remove("two")
	if cache.totalBytes != 0 {
		t.Fatalf("清理后仍有缓存计费 %d", cache.totalBytes)
	}
}
