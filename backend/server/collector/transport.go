package collector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/esp32-rss-display/backend/internal/protocol"
	"github.com/esp32-rss-display/backend/server/models"
	"github.com/gorilla/websocket"
)

type principalKey struct{}

type session struct {
	conn  *websocket.Conn
	queue chan protocol.Message
	done  chan struct{}
	once  sync.Once
}

func (c *session) send(m protocol.Message) {
	m.Version = protocol.Version
	select {
	case <-c.done:
		return
	default:
	}
	select {
	case c.queue <- m:
	case <-c.done:
	default:
		c.conn.Close()
	}
}

func (c *session) close() { c.once.Do(func() { close(c.done); c.conn.Close() }) }

func (s *Service) Mount(mux *http.ServeMux) {
	mux.Handle("GET /openapi/v1/feeds", s.authorize(http.HandlerFunc(s.listFeeds)))
	mux.Handle("GET /openapi/v1/proxy/ws", s.authorize(http.HandlerFunc(s.serveWS)))
	mux.Handle("POST /openapi/v1/results", s.authorize(http.HandlerFunc(s.postResult)))
	mux.Handle("POST /openapi/v1/assets", s.authorize(http.HandlerFunc(s.uploadAsset)))
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Service) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		if !strings.HasPrefix(h, "Bearer ") || strings.TrimSpace(h[7:]) == "" {
			reply(w, 401, map[string]string{"error": "需要代理 Bearer Token"})
			return
		}
		digest := sha256.Sum256([]byte(h[7:]))
		id := ""
		for name, expected := range s.credentials {
			if subtle.ConstantTimeCompare(digest[:], expected[:]) == 1 {
				id = name
			}
		}
		if id == "" {
			reply(w, 401, map[string]string{"error": "代理认证失败"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, id)))
	})
}

func (s *Service) listFeeds(w http.ResponseWriter, r *http.Request) {
	limit, offset := 100, 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			reply(w, 400, map[string]string{"error": "limit 必须为 1~500"})
			return
		}
		limit = n
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			reply(w, 400, map[string]string{"error": "offset 非法"})
			return
		}
		offset = n
	}
	db := s.db.WithContext(r.Context()).Model(&models.Feed{})
	if v := r.URL.Query().Get("enabled"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			reply(w, 400, map[string]string{"error": "enabled 非法"})
			return
		}
		db = db.Where("enabled = ?", enabled)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		reply(w, 500, map[string]string{"error": "读取订阅源失败"})
		return
	}
	feeds := []models.Feed{}
	if err := db.Order("id").Limit(limit).Offset(offset).Find(&feeds).Error; err != nil {
		reply(w, 500, map[string]string{"error": "读取订阅源失败"})
		return
	}
	reply(w, 200, map[string]any{"feeds": feeds, "total": total, "has_more": int64(offset+len(feeds)) < total})
}

func (s *Service) serveWS(w http.ResponseWriter, r *http.Request) {
	id := r.Context().Value(principalKey{}).(string)
	// 代理没有浏览器来源，避免已知 Token 被网页跨站建立连接。
	if r.Header.Get("Origin") != "" {
		reply(w, 403, map[string]string{"error": "代理连接不接受浏览器 Origin"})
		return
	}
	s.mu.Lock()
	if s.nodes[id].session != nil {
		s.mu.Unlock()
		reply(w, 409, map[string]string{"error": "代理已连接"})
		return
	}
	upgrader := websocket.Upgrader{HandshakeTimeout: 10 * time.Second}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.mu.Unlock()
		return
	}
	c := &session{conn: conn, queue: make(chan protocol.Message, 64), done: make(chan struct{})}
	// 在握手期间占用身份，防止两个连接同时登录。
	s.nodes[id].session = c
	s.mu.Unlock()
	defer func() {
		c.close()
		s.mu.Lock()
		if s.nodes[id].session == c {
			s.nodes[id].session = nil
		}
		s.mu.Unlock()
		s.Notify()
	}()
	conn.SetReadLimit(protocol.MaxMessageBytes)
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var hello protocol.Message
	if err := conn.ReadJSON(&hello); err != nil || hello.Version != protocol.Version || hello.Type != "hello" || hello.ProxyID != id || hello.Capacity < 1 || hello.Capacity > 32 {
		return
	}
	kinds := map[string]bool{}
	for _, k := range hello.Capabilities {
		if k != "" {
			kinds[k] = true
		}
	}
	s.mu.Lock()
	s.nodes[id].capacity = hello.Capacity
	// 未声明能力时保持 nil（按全部类型兼容）。
	if len(kinds) > 0 {
		s.nodes[id].kinds = kinds
	}
	s.nodes[id].lastSeen = time.Now()
	s.mu.Unlock()
	conn.SetReadDeadline(time.Now().Add(75 * time.Second))
	conn.SetPongHandler(func(string) error {
		s.mu.Lock()
		s.nodes[id].lastSeen = time.Now()
		s.mu.Unlock()
		return conn.SetReadDeadline(time.Now().Add(75 * time.Second))
	})
	go c.writeLoop()
	c.send(protocol.Message{Type: "welcome", ProxyID: id})
	s.Notify()
	for {
		var message protocol.Message
		if err := conn.ReadJSON(&message); err != nil {
			return
		}
		if message.Version != protocol.Version {
			return
		}
		s.mu.Lock()
		s.nodes[id].lastSeen = time.Now()
		s.mu.Unlock()
		conn.SetReadDeadline(time.Now().Add(75 * time.Second))
		switch message.Type {
		case "progress":
			s.mu.Lock()
			s.db.Model(&models.FetchJob{}).Where("id = ? AND proxy_id = ? AND lease = ? AND state = ?", message.TaskID, id, message.Lease, "running").Update("heartbeat_at", time.Now())
			s.mu.Unlock()
		case "result":
			if message.Result == nil {
				return
			}
			ack := s.acceptResult(id, *message.Result)
			c.send(protocol.Message{Type: "ack", Ack: &ack})
			s.Notify()
		default:
			c.send(protocol.Message{Type: "error", Error: "不支持的消息类型"})
		}
	}
}

func (c *session) writeLoop() {
	defer c.close()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-c.done:
			return
		case m := <-c.queue:
			c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.conn.WriteJSON(m); err != nil {
				return
			}
		case <-ping.C:
			if err := c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)); err != nil {
				return
			}
		}
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, protocol.MaxMessageBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("请求体必须只有一个 JSON 对象")
	}
	return nil
}

func (s *Service) postResult(w http.ResponseWriter, r *http.Request) {
	var result protocol.Result
	if err := decodeJSON(w, r, &result); err != nil {
		reply(w, 400, map[string]string{"error": err.Error()})
		return
	}
	ack := s.acceptResult(r.Context().Value(principalKey{}).(string), result)
	status := 200
	if !ack.Accepted {
		if ack.Terminal {
			status = 409
		} else {
			status = 503
		}
	}
	reply(w, status, ack)
	s.Notify()
}

func (s *Service) uploadAsset(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, protocol.MaxAssetBytes))
	if err != nil {
		reply(w, 413, map[string]string{"error": "图片超过限制"})
		return
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		reply(w, 400, map[string]string{"error": "图片必须为有效 JPEG"})
		return
	}
	if cfg.Width != s.cfg.RSS.ImageWidth || cfg.Height != s.cfg.RSS.ImageHeight {
		reply(w, 400, map[string]string{"error": "图片尺寸与任务要求不符"})
		return
	}
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		reply(w, 400, map[string]string{"error": "JPEG 数据不完整"})
		return
	}
	id := r.Header.Get("X-Task-ID")
	lease := r.Header.Get("X-Task-Lease")
	proxyID := r.Context().Value(principalKey{}).(string)
	s.mu.Lock()
	defer s.mu.Unlock()
	var job models.FetchJob
	if err := s.db.First(&job, "id = ?", id).Error; err != nil {
		reply(w, 409, map[string]string{"error": "任务不存在或已过期"})
		return
	}
	if err := s.checkJob(s.db, job, proxyID, lease); err != nil {
		reply(w, 409, map[string]string{"error": err.Error()})
		return
	}
	if job.Kind == "preview" {
		reply(w, 409, map[string]string{"error": "预览任务不允许上传图片"})
		return
	}
	sum := sha256.Sum256(data)
	asset := hex.EncodeToString(sum[:])
	dir := s.assetDir(job)
	if err := os.MkdirAll(dir, 0755); err != nil {
		reply(w, 500, map[string]string{"error": "无法创建暂存目录"})
		return
	}
	path := filepath.Join(dir, asset+".jpg")
	if _, err := os.Stat(path); err == nil {
		reply(w, 200, protocol.AssetReply{Asset: asset})
		return
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		reply(w, 500, map[string]string{"error": "无法读取暂存目录"})
		return
	}
	if len(files) >= protocol.MaxItems*2 {
		reply(w, 413, map[string]string{"error": "单任务图片数量超过限制"})
		return
	}
	f, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		reply(w, 500, map[string]string{"error": "无法保存图片"})
		return
	}
	name := f.Name()
	defer os.Remove(name)
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		reply(w, 500, map[string]string{"error": "图片写入失败"})
		return
	}
	if err := os.Rename(name, path); err != nil {
		reply(w, 500, map[string]string{"error": "图片保存失败"})
		return
	}
	reply(w, 200, protocol.AssetReply{Asset: asset})
}

func (s *Service) assetDir(job models.FetchJob) string {
	return filepath.Join(s.imageDir, ".incoming", job.ID, job.Lease)
}
