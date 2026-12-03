// 代理侧持久化缓存：待上报结果与本地 JPEG 资产原子落盘，
// 进程重启后恢复，防止 ACK 丢失导致重复抓取或结果丢失。
package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
)

const (
	assetsDirName  = "assets"  // 本地 JPEG 资产目录，文件名为内容哈希
	pendingDirName = "pending" // 待上报结果 JSON 目录
	tmpSuffix      = ".tmp"    // 原子写入的临时文件后缀
)

// Record 是一条待上报结果：Result 里的资产字段先放本地哈希，
// Files 记录本地哈希到远端资产标识的映射（空串表示尚未上传）。
type Record struct {
	Result    *protocol.Result
	Files     map[string]string // 本地hash -> 远端asset；空串=未上传
	CreatedAt time.Time
}

// recordFile 是 Record 的磁盘序列化格式。
type recordFile struct {
	Result    *protocol.Result  `json:"result"`
	Files     map[string]string `json:"files"`
	CreatedAt time.Time         `json:"created_at"`
}

// Cache 是进程内持有并落盘到 StateDir 的待上报结果集合。
type Cache struct {
	dir        string
	maxBytes   int64 // 资产总容量上限（字节）
	totalBytes int64

	mu       sync.Mutex
	byResult map[string]*Record // resultID -> record
	byTask   map[string]string  // taskID -> resultID，用于拦截重复抓取
}

// OpenCache 打开（必要时初始化）缓存目录，并恢复已持久化的待上报结果。
// 恢复时丢弃资产文件缺失的记录，避免上报出没有图片的“幽灵”结果。
func OpenCache(dir string, maxCacheMB int) (*Cache, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("缓存目录为空")
	}
	if err := os.MkdirAll(filepath.Join(dir, assetsDirName), 0o755); err != nil {
		return nil, fmt.Errorf("创建资产目录失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, pendingDirName), 0o755); err != nil {
		return nil, fmt.Errorf("创建待上报目录失败: %w", err)
	}

	c := &Cache{
		dir:      dir,
		maxBytes: int64(maxCacheMB) << 20,
		byResult: make(map[string]*Record),
		byTask:   make(map[string]string),
	}
	if err := c.load(); err != nil {
		return nil, err
	}
	c.cleanupOrphansLocked()
	for c.maxBytes > 0 && c.totalBytes > c.maxBytes && len(c.byResult) > 0 {
		c.removeLocked(c.oldestLocked().Result.ID)
	}
	return c, nil
}

// load 从磁盘恢复全部待上报记录，并统计资产总字节数。
func (c *Cache) load() error {
	entries, err := os.ReadDir(filepath.Join(c.dir, pendingDirName))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			// 清理可能残留的临时文件
			if strings.HasSuffix(e.Name(), tmpSuffix) {
				os.Remove(filepath.Join(c.dir, pendingDirName, e.Name()))
			}
			continue
		}
		raw, err := os.ReadFile(filepath.Join(c.dir, pendingDirName, e.Name()))
		if err != nil {
			log.Printf("[proxy] 读取缓存记录 %s 失败: %v", e.Name(), err)
			continue
		}
		var rf recordFile
		if err := json.Unmarshal(raw, &rf); err != nil || rf.Result == nil || rf.Result.ID == "" {
			log.Printf("[proxy] 缓存记录 %s 损坏，丢弃", e.Name())
			os.Remove(filepath.Join(c.dir, pendingDirName, e.Name()))
			continue
		}
		rec := &Record{Result: rf.Result, Files: rf.Files, CreatedAt: rf.CreatedAt}
		if rec.Files == nil {
			rec.Files = map[string]string{}
		}
		// 资产文件缺失的记录无法补报，直接丢弃
		missing := false
		for hash := range rec.Files {
			if _, err := os.Stat(c.assetPath(hash)); err != nil {
				log.Printf("[proxy] 记录 %s 缺少资产 %s，丢弃整条记录", rec.Result.ID, hash)
				missing = true
				break
			}
		}
		if missing {
			os.Remove(filepath.Join(c.dir, pendingDirName, e.Name()))
			continue
		}
		c.byResult[rec.Result.ID] = rec
		c.byTask[rec.Result.TaskID] = rec.Result.ID
	}
	c.totalBytes = c.computeBytesLocked()
	return nil
}

// assetPath 返回本地资产文件路径：assets/<sha256hex>.jpg。
func (c *Cache) assetPath(hash string) string {
	return filepath.Join(c.dir, assetsDirName, hash+".jpg")
}

// Add 持久化一条新结果及其本地 JPEG 资产（原子写入），超出容量上限时
// 按创建时间从最旧开始逐条丢弃未上报结果并告警。返回缓存中的记录。
func (c *Cache) Add(res *protocol.Result, images map[string][]byte) (*Record, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.cleanupOrphansLocked()

	rec := &Record{
		Result:    res,
		Files:     map[string]string{},
		CreatedAt: time.Now(),
	}

	var imageBytes int64
	for hash, data := range images {
		rec.Files[hash] = ""
		imageBytes += int64(len(data))
	}
	rf := &recordFile{Result: res, Files: rec.Files, CreatedAt: rec.CreatedAt}
	raw, err := json.Marshal(rf)
	if err != nil {
		return nil, err
	}
	if c.maxBytes > 0 && imageBytes+int64(len(raw)) > c.maxBytes {
		return nil, errors.New("单条结果超过缓存容量")
	}
	additional := func() int64 {
		n := int64(len(raw))
		for hash, data := range images {
			if !c.hashInUseLocked(hash) {
				n += int64(len(data))
			}
		}
		return n
	}
	for c.maxBytes > 0 && c.totalBytes+additional() > c.maxBytes && len(c.byResult) > 0 {
		oldest := c.oldestLocked()
		log.Printf("[proxy] 缓存已满，回收未确认结果 %s，服务器将按租约重试", oldest.Result.ID)
		c.removeLocked(oldest.Result.ID)
	}

	for hash, data := range images {
		if err := writeAtomic(c.assetPath(hash), data); err != nil {
			return nil, fmt.Errorf("写资产 %s 失败: %w", hash, err)
		}
	}
	if err := c.saveLocked(rec.Result.ID, rf); err != nil {
		return nil, err
	}

	c.byResult[res.ID] = rec
	c.byTask[res.TaskID] = res.ID
	c.totalBytes = c.computeBytesLocked()
	return rec, nil
}

// oldestLocked 返回创建时间最早的一条记录。
func (c *Cache) oldestLocked() *Record {
	var oldest *Record
	for _, rec := range c.byResult {
		if oldest == nil || rec.CreatedAt.Before(oldest.CreatedAt) {
			oldest = rec
		}
	}
	return oldest
}

// GetByTask 返回任务对应的待上报记录，用于拦截重复抓取。
func (c *Cache) GetByTask(taskID string) *Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, ok := c.byTask[taskID]
	if !ok {
		return nil
	}
	return c.byResult[id]
}

// All 按创建时间升序返回全部记录快照。
func (c *Cache) All() []*Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	list := make([]*Record, 0, len(c.byResult))
	for _, rec := range c.byResult {
		list = append(list, rec)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
	return list
}

// MarkUploaded 记录本地哈希已上传为远端资产，并立即落盘。
func (c *Cache) MarkUploaded(resultID, localHash, remoteAsset string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.byResult[resultID]
	if !ok {
		return nil
	}
	rec.Files[localHash] = remoteAsset
	return c.saveLocked(resultID, &recordFile{Result: rec.Result, Files: rec.Files, CreatedAt: rec.CreatedAt})
}

// Publish 把记录中结果对象的当前状态（资产已替换为远端标识）落盘，
// 保证断线重连后重发的是同一份内容。
func (c *Cache) Publish(resultID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.byResult[resultID]
	if !ok {
		return nil
	}
	return c.saveLocked(resultID, &recordFile{Result: rec.Result, Files: rec.Files, CreatedAt: rec.CreatedAt})
}

// ReplaceAssets 把结果里仍指向本地哈希的资产字段替换为远端标识；
// 尚未上传成功的哈希替换为空串，绝不把本地哈希泄漏给服务器。
func (c *Cache) ReplaceAssets(resultID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.byResult[resultID]
	if !ok {
		return
	}
	for i := range rec.Result.Items {
		if remote, isLocal := rec.Files[rec.Result.Items[i].Asset]; isLocal {
			rec.Result.Items[i].Asset = remote
		}
	}
	for i := range rec.Result.Images {
		if remote, isLocal := rec.Files[rec.Result.Images[i].Asset]; isLocal {
			rec.Result.Images[i].Asset = remote
		}
	}
}

// PendingUploads 返回尚未上传成功的本地资产哈希列表。
func (c *Cache) PendingUploads(resultID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.byResult[resultID]
	if !ok {
		return nil
	}
	var pending []string
	for hash, remote := range rec.Files {
		if remote == "" {
			pending = append(pending, hash)
		}
	}
	return pending
}

// SnapshotResult 返回结果对象的深拷贝，供跨连接发送使用，
// 避免与仍在处理的任务并发读写同一对象。
func (c *Cache) SnapshotResult(resultID string) *protocol.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.byResult[resultID]
	if !ok {
		return nil
	}
	return c.snapshotResultLocked(rec)
}

// AssetPath 返回本地资产文件的绝对路径，供上传时读取。
func (c *Cache) AssetPath(hash string) string {
	return c.assetPath(hash)
}

// SnapshotRecord 返回记录的深拷贝（结果与文件映射），供补报流程
// 使用，避免与任务执行或上传并发修改同一对象。
func (c *Cache) SnapshotRecord(resultID string) *Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.byResult[resultID]
	if !ok {
		return nil
	}
	cp := &Record{
		Result:    c.snapshotResultLocked(rec),
		Files:     make(map[string]string, len(rec.Files)),
		CreatedAt: rec.CreatedAt,
	}
	for k, v := range rec.Files {
		cp.Files[k] = v
	}
	return cp
}

// snapshotResultLocked 深拷贝结果对象；调用方必须持有 c.mu。
func (c *Cache) snapshotResultLocked(rec *Record) *protocol.Result {
	cp := *rec.Result
	if len(rec.Result.Items) > 0 {
		cp.Items = make([]protocol.Item, len(rec.Result.Items))
		copy(cp.Items, rec.Result.Items)
	}
	if len(rec.Result.Images) > 0 {
		cp.Images = make([]protocol.ImageResult, len(rec.Result.Images))
		copy(cp.Images, rec.Result.Images)
	}
	if len(rec.Result.Payload) > 0 {
		cp.Payload = make([]byte, len(rec.Result.Payload))
		copy(cp.Payload, rec.Result.Payload)
	}
	return &cp
}

// Remove 删除一条记录：落盘 JSON 一并移除，资产文件在无其他记录引用
// 时才删除（同一张图可能被多个条目共用）。
func (c *Cache) Remove(resultID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(resultID)
}

// removeLocked 完成删除并回收孤儿资产。
func (c *Cache) removeLocked(resultID string) {
	rec, ok := c.byResult[resultID]
	if !ok {
		return
	}
	delete(c.byResult, resultID)
	delete(c.byTask, rec.Result.TaskID)
	os.Remove(filepath.Join(c.dir, pendingDirName, resultID+".json"))

	for hash := range rec.Files {
		if !c.hashInUseLocked(hash) {
			os.Remove(c.assetPath(hash))
		}
	}
	c.totalBytes = c.computeBytesLocked()
}

// hashInUseLocked 检查某内容哈希是否仍被其他记录引用。
func (c *Cache) hashInUseLocked(hash string) bool {
	for _, rec := range c.byResult {
		if _, ok := rec.Files[hash]; ok {
			return true
		}
	}
	return false
}

// CleanupExpired 丢弃超过 maxAge 的陈旧记录：任务的固定 Deadline 只有
// 5 分钟，超龄结果服务器早已放弃，留着只会白占缓存容量。
func (c *Cache) CleanupExpired(maxAge time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	removed := 0
	cutoff := time.Now().Add(-maxAge)
	for _, rec := range c.byResult {
		if rec.CreatedAt.Before(cutoff) {
			log.Printf("[proxy] 丢弃超龄未确认结果 %s（任务 %s）", rec.Result.ID, rec.Result.TaskID)
			c.removeLocked(rec.Result.ID)
			removed++
		}
	}
	return removed
}

// computeBytesLocked 统计当前所有记录引用的资产总字节数。
func (c *Cache) computeBytesLocked() int64 {
	var total int64
	seen := map[string]bool{}
	for id, rec := range c.byResult {
		if info, err := os.Stat(filepath.Join(c.dir, pendingDirName, id+".json")); err == nil {
			total += info.Size()
		}
		for hash := range rec.Files {
			if seen[hash] {
				continue
			}
			seen[hash] = true
			if info, err := os.Stat(c.assetPath(hash)); err == nil {
				total += info.Size()
			}
		}
	}
	return total
}

// saveLocked 原子写入记录 JSON。
func (c *Cache) saveLocked(resultID string, rf *recordFile) error {
	raw, err := json.Marshal(rf)
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(c.dir, pendingDirName, resultID+".json"), raw); err != nil {
		return err
	}
	c.totalBytes = c.computeBytesLocked()
	for c.maxBytes > 0 && c.totalBytes > c.maxBytes && len(c.byResult) > 0 {
		c.removeLocked(c.oldestLocked().Result.ID)
	}
	return nil
}

// cleanupOrphansLocked 回收崩溃或写盘失败遗留的无引用资产。
func (c *Cache) cleanupOrphansLocked() {
	used := map[string]bool{}
	for _, r := range c.byResult {
		for h := range r.Files {
			used[h+".jpg"] = true
		}
	}
	entries, err := os.ReadDir(filepath.Join(c.dir, assetsDirName))
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && !used[e.Name()] {
			os.Remove(filepath.Join(c.dir, assetsDirName, e.Name()))
		}
	}
	c.totalBytes = c.computeBytesLocked()
}

// writeAtomic 先写临时文件再 rename，保证进程任意时刻被杀都不会留下
// 半截的 JSON 或 JPEG。
func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "cache-*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
