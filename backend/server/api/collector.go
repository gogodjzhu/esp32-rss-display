package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"

	"github.com/esp32-rss-display/backend/internal/protocol"
)

// Collector 是采集代理体系对 API 层暴露的唯一入口。
// 服务器不再直接访问订阅源或原图，所有上游请求都交给采集代理执行：
//   - Preview 同步预览一个待新增的订阅源；
//   - Refresh 触发一次按需采集；
//   - Notify 通知调度器订阅源集合发生变化；
//   - Snapshot 返回代理与各源任务的只读快照。
//
// 该接口在启动时注入一次，之后只读使用，因此读写用 RWMutex 保护即可。
type Collector interface {
	Preview(ctx context.Context, url string) (*protocol.Preview, error)
	Refresh(ctx context.Context, feedID uint) error
	Notify()
	Snapshot() protocol.Status
}

var (
	collectorMu sync.RWMutex
	collector   Collector
)

// SetCollector 由 main 在启动时注入采集器；传 nil 可关闭采集能力。
func SetCollector(c Collector) {
	collectorMu.Lock()
	collector = c
	collectorMu.Unlock()
}

// activeCollector 返回当前注入的采集器，未注入时为 nil。
func activeCollector() Collector {
	collectorMu.RLock()
	defer collectorMu.RUnlock()
	return collector
}

// notifyCollector 在订阅源增删改成功后通知调度器重新计算任务。
// 未注入采集器时静默跳过，方便主机测试与无代理部署。
func notifyCollector() {
	if c := activeCollector(); c != nil {
		c.Notify()
	}
}

// collectorUnavailable 表示采集代理尚未就绪，属于可重试的服务端状态。
func collectorUnavailable() error {
	return &protocol.Error{
		Status:  http.StatusServiceUnavailable,
		Message: "采集代理未就绪，暂时无法预览或刷新订阅源",
	}
}

// writeCollectorError 把采集器错误映射为 HTTP 响应：
// protocol.Error 保留其状态码（如 422/503/504、刷新时的 404/409），
// 其他未知错误统一按 500 处理，避免把内部故障误报成订阅源格式错误。
func writeCollectorError(w http.ResponseWriter, err error) {
	var pe *protocol.Error
	if errors.As(err, &pe) && pe.Status >= 400 && pe.Status <= 599 {
		writeError(w, pe.Status, pe.Message)
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

// AdminRefreshFeed 手动触发某个订阅源的采集。
// 禁用源由采集器返回 409，源不存在返回 404，这里只做状态码透传。
func AdminRefreshFeed(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法的 feed id")
		return
	}

	c := activeCollector()
	if c == nil {
		writeCollectorError(w, collectorUnavailable())
		return
	}
	if err := c.Refresh(r.Context(), uint(id)); err != nil {
		writeCollectorError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued"})
}

// AdminProxies 返回当前采集代理列表；没有代理时返回空数组而不是 null。
func AdminProxies(w http.ResponseWriter, r *http.Request) {
	proxies := []protocol.ProxyStatus{}
	if c := activeCollector(); c != nil {
		if snap := c.Snapshot(); snap.Proxies != nil {
			proxies = snap.Proxies
		}
	}
	writeJSON(w, http.StatusOK, proxies)
}
