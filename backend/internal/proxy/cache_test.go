package proxy

// 缓存测试：持久化与重启恢复、上传状态落盘、ack 清理、容量淘汰、
// 损坏记录与缺失资产的防御性丢弃。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
)

func testResult(id string) *protocol.Result {
	return &protocol.Result{
		ID:     id,
		TaskID: "task-" + id,
		Lease:  "lease-1",
		Items:  []protocol.Item{{Title: "标题", URL: "http://example.com/a", Asset: "hash1"}},
	}
}

func fakeImages() map[string][]byte {
	return map[string][]byte{"hash1": []byte("fake-jpeg-bytes")}
}

func TestCachePersistAndRecover(t *testing.T) {
	dir := t.TempDir()
	cache, err := OpenCache(dir, 64)
	if err != nil {
		t.Fatalf("打开缓存失败: %v", err)
	}
	rec, err := cache.Add(testResult("r1"), fakeImages())
	if err != nil {
		t.Fatalf("写入记录失败: %v", err)
	}
	if len(rec.Files) != 1 {
		t.Fatalf("Files 应包含一个本地资产, got %v", rec.Files)
	}
	// 资产应原子落盘
	if _, err := os.Stat(filepath.Join(dir, "assets", "hash1.jpg")); err != nil {
		t.Fatalf("资产文件缺失: %v", err)
	}

	// 重启恢复
	cache2, err := OpenCache(dir, 64)
	if err != nil {
		t.Fatalf("重开缓存失败: %v", err)
	}
	got := cache2.GetByTask("task-r1")
	if got == nil || got.Result.ID != "r1" {
		t.Fatalf("重启后应按任务恢复记录: %+v", got)
	}
	if len(cache2.All()) != 1 {
		t.Fatalf("重启后应恢复 1 条记录, got %d", len(cache2.All()))
	}
	if err := cache2.MarkUploaded("r1", "hash1", "remote-asset-1"); err != nil {
		t.Fatalf("记录上传状态失败: %v", err)
	}
	if p := cache2.PendingUploads("r1"); len(p) != 0 {
		t.Fatalf("上传完成后不应有待上传资产: %v", p)
	}

	// 再次重启验证上传映射已落盘
	cache3, err := OpenCache(dir, 64)
	if err != nil {
		t.Fatalf("重开缓存失败: %v", err)
	}
	if p := cache3.PendingUploads("r1"); len(p) != 0 {
		t.Fatalf("重启后上传映射丢失: %v", p)
	}
}

func TestCacheRemoveCleansFiles(t *testing.T) {
	dir := t.TempDir()
	cache, err := OpenCache(dir, 64)
	if err != nil {
		t.Fatalf("打开缓存失败: %v", err)
	}
	if _, err := cache.Add(testResult("r1"), fakeImages()); err != nil {
		t.Fatalf("写入记录失败: %v", err)
	}
	cache.Remove("r1")
	if _, err := os.Stat(filepath.Join(dir, "assets", "hash1.jpg")); !os.IsNotExist(err) {
		t.Fatal("删除后孤儿资产应被回收")
	}
	if _, err := os.Stat(filepath.Join(dir, "pending", "r1.json")); !os.IsNotExist(err) {
		t.Fatal("删除后记录 JSON 应被移除")
	}
	if cache.GetByTask("task-r1") != nil {
		t.Fatal("删除后按任务查询应为空")
	}
}

func TestCacheEvictionByCapacity(t *testing.T) {
	dir := t.TempDir()
	// 1MB 上限，每条记录 400KB：第三条写入后总量超限，淘汰最旧的 r1
	cache, err := OpenCache(dir, 1)
	if err != nil {
		t.Fatalf("打开缓存失败: %v", err)
	}
	for _, id := range []string{"r1", "r2", "r3"} {
		images := map[string][]byte{"hash-" + id: bytes1(400 << 10)}
		res := testResult(id)
		res.Items[0].Asset = "hash-" + id
		if _, err := cache.Add(res, images); err != nil {
			t.Fatalf("写入 %s 失败: %v", id, err)
		}
	}
	all := cache.All()
	if len(all) != 2 {
		t.Fatalf("容量淘汰后应剩 2 条, got %d", len(all))
	}
	if all[0].Result.ID != "r2" || all[1].Result.ID != "r3" {
		t.Fatalf("应淘汰最旧的 r1, got %s,%s", all[0].Result.ID, all[1].Result.ID)
	}
}

func TestCacheDropsCorruptAndIncompleteRecords(t *testing.T) {
	dir := t.TempDir()
	cache, err := OpenCache(dir, 64)
	if err != nil {
		t.Fatalf("打开缓存失败: %v", err)
	}
	if _, err := cache.Add(testResult("r1"), fakeImages()); err != nil {
		t.Fatalf("写入记录失败: %v", err)
	}

	// 损坏的 JSON 会被重开时丢弃
	if err := os.WriteFile(filepath.Join(dir, "pending", "bad.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 资产文件被删的记录也应被丢弃
	os.Remove(filepath.Join(dir, "assets", "hash1.jpg"))

	cache2, err := OpenCache(dir, 64)
	if err != nil {
		t.Fatalf("重开缓存失败: %v", err)
	}
	if len(cache2.All()) != 0 {
		t.Fatalf("损坏/缺资产的记录应被丢弃, got %d", len(cache2.All()))
	}
	if _, err := os.Stat(filepath.Join(dir, "pending", "bad.json")); !os.IsNotExist(err) {
		t.Fatal("损坏的 JSON 应被清理")
	}
}

func TestCacheCleanupExpired(t *testing.T) {
	dir := t.TempDir()
	cache, err := OpenCache(dir, 64)
	if err != nil {
		t.Fatalf("打开缓存失败: %v", err)
	}
	rec, err := cache.Add(testResult("r1"), fakeImages())
	if err != nil {
		t.Fatalf("写入记录失败: %v", err)
	}
	rec.CreatedAt = time.Now().Add(-25 * time.Hour)
	// 直接改磁盘上的时间再重开，验证超龄清理
	cache.Publish("r1")
	raw, _ := os.ReadFile(filepath.Join(dir, "pending", "r1.json"))
	raw = []byte(strings.Replace(string(raw), rec.CreatedAt.Format(time.RFC3339Nano), time.Now().Add(-25*time.Hour).Format(time.RFC3339Nano), 1))
	os.WriteFile(filepath.Join(dir, "pending", "r1.json"), raw, 0o644)

	cache2, err := OpenCache(dir, 64)
	if err != nil {
		t.Fatalf("重开缓存失败: %v", err)
	}
	if removed := cache2.CleanupExpired(24 * time.Hour); removed != 1 {
		t.Fatalf("应清理 1 条超龄记录, got %d", removed)
	}
	if len(cache2.All()) != 0 {
		t.Fatal("清理后缓存应为空")
	}
}

func bytes1(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}
