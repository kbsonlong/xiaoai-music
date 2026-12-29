package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/arbiter"
	"github.com/kbsonlong/xiaoai-music/internal/library"
	"github.com/kbsonlong/xiaoai-music/internal/voice"
)

// resolveTimeout 是 /api/play 解析（在线搜索+取链）的硬超时。
const resolveTimeout = 15 * time.Second

// Server 承载 REST API + 音频流。全部端点走同一 JSON 错误格式
// {"error": "..."}；/health 一并挂在这里，main 只需挂 Handler()。
type Server struct {
	ctl *Controller
	lib *library.Library
	arb *arbiter.Arbiter

	qr     QRLogin            // 扫码登录实现（*mina.Engine），可为 nil
	qrPoll qrPollSingleFlight // PollQRLogin 单飞闸（30s 长轮询防堆叠）
	poem   *poemSessions
	tts    PoemTTS // /api/tts 文本播报（与古诗课堂共用同一 miplay TTS）
}

// New 构造 HTTP 服务。
func New(ctl *Controller, lib *library.Library, arb *arbiter.Arbiter) *Server {
	return &Server{ctl: ctl, lib: lib, arb: arb}
}

// SetPoemTTS 为古诗课堂设置小爱音箱播报器；同一实例供 /api/tts 使用。
func (s *Server) SetPoemTTS(tts PoemTTS) {
	s.poem = newPoemSessions(tts)
	s.tts = tts
}

// PoemRecordHandler 将新云端对话记录交给古诗课堂；未配置课堂时正常交给 Parser。
func (s *Server) PoemRecordHandler(r voice.Record) bool {
	return s.poem != nil && s.poem.acceptRecord(r)
}

// Handler 返回全部路由（含 /health 与 /audio/）。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/play", s.handlePlay)
	mux.HandleFunc("POST /api/pause", s.simple(func() { s.ctl.arb.Pause() }))
	mux.HandleFunc("POST /api/resume", s.simple(func() { s.ctl.arb.Resume() }))
	mux.HandleFunc("POST /api/skip", s.simple(func() { s.ctl.arb.Skip() }))
	mux.HandleFunc("POST /api/volume", s.handleVolume)
	mux.HandleFunc("POST /api/library/rescan", s.handleRescan)
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("POST /api/login/qr/start", s.handleQRStart)
	mux.HandleFunc("GET /api/login/qr/status", s.handleQRPoll)
	mux.HandleFunc("GET /api/devices", s.handleDevices)
	mux.HandleFunc("POST /api/device/select", s.handleDeviceSelect)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("POST /api/poem/session/start", s.handlePoemStart)
	mux.HandleFunc("GET /api/poem/session", s.handlePoemSession)
	mux.HandleFunc("POST /api/poem/session/stop", s.handlePoemStop)
	mux.HandleFunc("POST /api/tts", s.handleTTS)
	mux.Handle("GET /audio/", s.lib.AudioHandler())
	mux.HandleFunc("GET /health", handleHealth)
	return mux
}

// handleHealth 存活探针（保留 main.go 原语义）。
func handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "xiaoai-music"})
}

// playReq 是 POST /api/play 的请求体。
type playReq struct {
	Query   string `json:"query"`   // 自然语言 query（本地优先 + 在线兜底）
	TrackID string `json:"trackId"` // 本地曲库 trackID（Web UI 点播，只走本地）
	Now     bool   `json:"now"`     // true=打断替换（PlayNow）；false=追加队列（Enqueue）
}

// playBodyLimit 是 /api/play 请求体上限：合法请求只有几十字节，防止恶意大包。
const playBodyLimit = 64 << 10

// handlePlay 统一入口：trackId 优先精确点播本地曲目；否则 query 先走
// Resolver（本地优先，在线兜底），再按 now 分流到 PlayNow/Enqueue。
func (s *Server) handlePlay(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, playBodyLimit)
	var req playReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if req.Query == "" && req.TrackID == "" {
		writeErr(w, http.StatusBadRequest, "query 或 trackId 必填其一")
		return
	}
	// Resolve 涉在线搜索+取链，给硬超时防请求悬挂。
	ctx := r.Context()
	// 复用 Controller 的指令语义；解析超时由 Resolver 的 ctx 控制。
	// （HTTP 请求自带客户端超时，这里再兜一层。）
	cctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	var err error
	if req.TrackID != "" { // 两者都给时 trackId 优先（精确匹配语义更强）
		err = s.ctl.PlayTrackID(cctx, req.TrackID, req.Now)
	} else {
		err = s.ctl.Play(cctx, req.Query, req.Now)
	}
	if err != nil {
		if errors.Is(err, ErrNoPlayableSource) {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "now": req.Now, "query": req.Query})
}

// ttsTimeout 是 /api/tts 单次播报上限（Agent 回复通常 <30s，留足余量）。
const ttsTimeout = 120 * time.Second

// ttsMaxText 限制 /api/tts 文本长度（rune 数）：短回复通道，超长走古诗课。
const ttsMaxText = 200

// ttsReq 是 POST /api/tts 的请求体。
type ttsReq struct {
	Text string `json:"text"`
}

// handleTTS 让音箱播报一段文本（Agent 大脑的语音反馈通道）。
func (s *Server) handleTTS(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, playBodyLimit)
	var req ttsReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	req.Text = strings.TrimSpace(req.Text)
	if req.Text == "" {
		writeErr(w, http.StatusBadRequest, "text 必填")
		return
	}
	if len([]rune(req.Text)) > ttsMaxText {
		writeErr(w, http.StatusBadRequest, "text 超长（上限 200 字）")
		return
	}
	if s.tts == nil {
		writeErr(w, http.StatusServiceUnavailable, "未配置 TTS 服务")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), ttsTimeout)
	defer cancel()
	if err := s.tts.Speak(ctx, req.Text); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// simple 包装无参数指令端点（pause/resume/skip）。
func (s *Server) simple(fn func()) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		fn()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// handleRescan 重新扫描本地曲库。
func (s *Server) handleRescan(w http.ResponseWriter, _ *http.Request) {
	if err := s.lib.Rescan(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tracks": len(s.lib.Tracks())})
}

// statusResp 是 GET /api/status 的响应：arbiter 快照 + 统一音量。
// LastErr 透出（为什么没声音），Current/Queue 摘要只留可读字段。
type statusResp struct {
	Playing bool         `json:"playing"`
	Paused  bool         `json:"paused"`
	Volume  int          `json:"volume"`
	Current *trackBrief  `json:"current"`
	Queue   []trackBrief `json:"queue"`
	LastErr string       `json:"lastErr,omitempty"`
	Mina    string       `json:"mina,omitempty"` // ok=已登录 none=未登录（扫码 UI）
}

// trackBrief 是 Item 的对外摘要。
type trackBrief struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Source string `json:"source"`
	URL    string `json:"url"`
}

func brief(it arbiter.Item) trackBrief {
	return trackBrief{ID: it.Track.ID, Title: it.Track.Title, Artist: it.Track.Artist, Source: it.Track.Source, URL: it.URL}
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	snap := s.arb.Snapshot()
	resp := statusResp{
		Playing: snap.Playing,
		Paused:  snap.Paused,
		Volume:  s.ctl.Volume(),
		Queue:   make([]trackBrief, 0, len(snap.Queue)),
	}
	if snap.Current != nil {
		b := brief(*snap.Current)
		resp.Current = &b
	}
	for _, it := range snap.Queue {
		resp.Queue = append(resp.Queue, brief(it))
	}
	if snap.LastErr != nil {
		resp.LastErr = snap.LastErr.Error()
	}
	resp.Mina = s.minaState()
	writeJSON(w, http.StatusOK, resp)
}

// handleSearch 处理 GET /api/search?q=...：本地+在线候选列表（Web UI
// 搜索框用）。只列表不解析取链；在线源故障时静默降级为仅本地结果。
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeErr(w, http.StatusBadRequest, "q 不能为空")
		return
	}
	// 复用解析超时：在线搜索是唯一可能慢的路径。
	ctx, cancel := context.WithTimeout(r.Context(), resolveTimeout)
	defer cancel()
	tracks := s.ctl.res.Search(ctx, q)
	out := make([]trackBrief, 0, len(tracks))
	for _, t := range tracks {
		out = append(out, trackBrief{
			ID:     t.ID,
			Title:  t.Title,
			Artist: t.Artist,
			Source: t.Source,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": out})
}

// volumeReq 音量请求体：volume（绝对值）与 delta（相对增减）二选一，
// 都给时 volume 优先。
type volumeReq struct {
	Volume *int `json:"volume"`
	Delta  *int `json:"delta"`
}

// handleVolume 处理 POST /api/volume：设置或增减统一音量（Controller
// 已夹紧 0-100）。返回设置后的实际音量，Web UI 的 ± 按钮直接用 delta。
func (s *Server) handleVolume(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, playBodyLimit)
	var req volumeReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	var applied bool
	switch {
	case req.Volume != nil:
		applied = true
		if err := s.ctl.SetVolume(*req.Volume); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	case req.Delta != nil:
		applied = true
		if err := s.ctl.AddVolume(*req.Delta); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if !applied {
		writeErr(w, http.StatusBadRequest, "volume 或 delta 必填其一")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"volume": s.ctl.Volume()})
}

// writeJSON 统一 JSON 成功响应。
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// writeErr 统一 JSON 错误响应：{"error": "..."}。
func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}
