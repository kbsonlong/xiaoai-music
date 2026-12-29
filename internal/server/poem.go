package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kbsonlong/xiaoai-music/internal/voice"
)

const (
	poemTTSDefaultURL = "http://127.0.0.1:9901/tts"
	poemTTSVoice      = "zh-CN-XiaoxiaoNeural"
	poemMaxText       = 1200
	poemEventLimit    = 40
)

var errPoemBusy = errors.New("音箱正在播报，请等播报结束后再开始下一首")

// PoemTTS 由小爱音箱播放教学与互动反馈；Speak 需在播报结束后返回。
type PoemTTS interface {
	Speak(context.Context, string) error
}

type miPlayTTS struct {
	url  string
	http *http.Client
}

// NewMiPlayTTS 连接本机 MiPlay 流式 TTS 服务。该服务以 blocking job
// 返回，因而可以把“播放完成”作为进入背诵等待状态的边界。
func NewMiPlayTTS(endpoint string) PoemTTS {
	if strings.TrimSpace(endpoint) == "" {
		endpoint = poemTTSDefaultURL
	}
	return &miPlayTTS{
		url:  endpoint,
		http: &http.Client{Timeout: 6 * time.Minute},
	}
}

func (t *miPlayTTS) Speak(ctx context.Context, text string) error {
	body, err := json.Marshal(map[string]any{
		"text": text, "voice": poemTTSVoice, "rate": "+0%", "blocking": true,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.http.Do(req)
	if err != nil {
		return fmt.Errorf("连接小爱音箱 TTS 服务失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("小爱音箱 TTS HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var job struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&job); err != nil {
		return fmt.Errorf("解析小爱音箱 TTS job: %w", err)
	}
	if job.Status != "done" {
		if job.Error == "" {
			job.Error = "状态 " + job.Status
		}
		return fmt.Errorf("小爱音箱播报未完成: %s", job.Error)
	}
	return nil
}

// poemStartReq 是学习页提交的古诗。文本长度受限，避免把 TTS 当作任意长文本代理。
type poemStartReq struct {
	Title  string `json:"title"`
	Author string `json:"author"`
	Text   string `json:"text"`
}

type poemEvent struct {
	ID         uint64 `json:"id"`
	Transcript string `json:"transcript"`
	Reply      string `json:"reply"`
	Matched    int    `json:"matched"`
	Total      int    `json:"total"`
	Time       int64  `json:"time"`
}

type poemSession struct {
	ID            string
	Title         string
	Author        string
	Text          string
	Lines         []string
	State         string
	StartedAt     int64
	ListeningFrom int64
	NextLine      int
	Spoken        string
	LastRecord    voice.Record
	Completed     bool
	Error         string
	NextEventID   uint64
	Events        []poemEvent
	UpdatedAt     int64
}

type poemSnapshot struct {
	ID        string      `json:"id"`
	Title     string      `json:"title"`
	Author    string      `json:"author"`
	State     string      `json:"state"`
	NextLine  int         `json:"nextLine"`
	Total     int         `json:"totalLines"`
	Error     string      `json:"error,omitempty"`
	Events    []poemEvent `json:"events"`
	UpdatedAt int64       `json:"updatedAt"`
}

type poemSessions struct {
	mu     sync.Mutex
	tts    PoemTTS
	active *poemSession
	nextID uint64
}

func newPoemSessions(tts PoemTTS) *poemSessions {
	return &poemSessions{tts: tts}
}

func poemLines(text string) []string {
	lines := strings.FieldsFunc(text, func(r rune) bool {
		return strings.ContainsRune("，。！？；、\n\r", r)
	})
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (m *poemSessions) start(req poemStartReq) (poemSnapshot, error) {
	req.Title, req.Author, req.Text = strings.TrimSpace(req.Title), strings.TrimSpace(req.Author), strings.TrimSpace(req.Text)
	if req.Title == "" || req.Text == "" {
		return poemSnapshot{}, errors.New("title 和 text 必填")
	}
	if len([]rune(req.Text)) > poemMaxText {
		return poemSnapshot{}, fmt.Errorf("古诗内容不能超过 %d 个字符", poemMaxText)
	}
	lines := poemLines(req.Text)
	if len(lines) == 0 {
		return poemSnapshot{}, errors.New("没有可朗读的诗句")
	}

	m.mu.Lock()
	if m.active != nil && (m.active.State == "playing" || m.active.State == "replying") {
		m.mu.Unlock()
		return poemSnapshot{}, errPoemBusy
	}
	m.nextID++
	id := fmt.Sprintf("poem-%d-%d", time.Now().UnixNano(), m.nextID)
	s := &poemSession{
		ID: id, Title: req.Title, Author: req.Author, Text: req.Text,
		Lines: lines, State: "playing", StartedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix(),
	}
	m.active = s
	snap := snapshotPoem(s, 0)
	m.mu.Unlock()

	opening := fmt.Sprintf("小朋友，古诗小课堂开始啦。今天我们学习《%s》。%s。请听老师读一遍。%s。现在轮到你背诵啦，请一句一句背出来；需要提示时说提示，背完后说我背完了。", req.Title, req.Author, req.Text)
	go m.speakOpening(id, opening)
	return snap, nil
}

func (m *poemSessions) speakOpening(id, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	err := m.tts.Speak(ctx, text)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || m.active.ID != id || m.active.State != "playing" {
		return
	}
	if err != nil {
		m.active.State = "error"
		m.active.Error = err.Error()
	} else {
		m.active.State = "listening"
		m.active.ListeningFrom = time.Now().Unix()
	}
	m.active.UpdatedAt = time.Now().Unix()
}

// acceptRecord 只处理课堂期间的新云端 query。调用方在课堂活动时消费
// 记录，避免背诗内容被常规 Parser 当作点歌/控制指令。
func (m *poemSessions) acceptRecord(r voice.Record) bool {
	m.mu.Lock()
	if m.active == nil {
		m.mu.Unlock()
		return false
	}
	s := m.active
	if s.State == "playing" || s.State == "replying" {
		m.mu.Unlock()
		return true
	}
	if s.State != "listening" {
		m.mu.Unlock()
		return false
	}
	if r.Time < s.ListeningFrom || (r.Time == s.LastRecord.Time && r.Query == s.LastRecord.Query) {
		m.mu.Unlock()
		return true
	}
	query := strings.TrimSpace(r.Query)
	if query == "" {
		m.mu.Unlock()
		return true
	}
	s.LastRecord = r
	reply, matched, done := poemReply(s, query)
	s.NextLine = matched
	s.Completed = done
	s.State = "replying"
	s.UpdatedAt = time.Now().Unix()
	s.NextEventID++
	s.Events = append(s.Events, poemEvent{
		ID: s.NextEventID, Transcript: query, Reply: reply,
		Matched: matched, Total: len(s.Lines), Time: r.Time,
	})
	if len(s.Events) > poemEventLimit {
		s.Events = append([]poemEvent(nil), s.Events[len(s.Events)-poemEventLimit:]...)
	}
	id := s.ID
	m.mu.Unlock()

	go m.speakReply(id, reply, done)
	return true
}

func (m *poemSessions) speakReply(id, text string, completed bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	err := m.tts.Speak(ctx, text)
	cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || m.active.ID != id || m.active.State != "replying" {
		return
	}
	if err != nil {
		m.active.State = "error"
		m.active.Error = err.Error()
	} else if completed {
		m.active.State = "completed"
	} else {
		m.active.State = "listening"
	}
	m.active.UpdatedAt = time.Now().Unix()
}

func poemReply(s *poemSession, query string) (reply string, matched int, completed bool) {
	spoken := normalizePoem(query)
	if strings.Contains(query, "从头") || strings.Contains(query, "重新") || strings.Contains(query, "再来一次") {
		s.Spoken = ""
		return "没关系，我们从第一句重新开始。准备好了吗？", 0, false
	}
	if strings.Contains(query, "提示") || strings.Contains(query, "不会") || strings.Contains(query, "想不起来") {
		return poemHint(s), s.NextLine, false
	}
	if strings.Contains(query, "背完") || strings.Contains(query, "背好了") || strings.Contains(query, "结束") {
		if s.NextLine == len(s.Lines) {
			return fmt.Sprintf("太棒啦！你把《%s》完整背出来了，今天的古诗打卡成功！", s.Title), s.NextLine, true
		}
		return fmt.Sprintf("已经背到第%d句啦，还有%d句。%s", s.NextLine, len(s.Lines)-s.NextLine, poemHint(s)), s.NextLine, false
	}

	s.Spoken += spoken
	matched = s.NextLine
	cursor := 0
	for matched < len(s.Lines) {
		line := normalizePoem(s.Lines[matched])
		if line == "" {
			matched++
			continue
		}
		rel := strings.Index(spoken[cursor:], line)
		if rel < 0 {
			break
		}
		cursor += rel + len(line)
		matched++
	}
	whole := normalizePoem(s.Text)
	if whole != "" && strings.Contains(s.Spoken, whole) {
		matched = len(s.Lines)
	}
	if matched > s.NextLine {
		if matched == len(s.Lines) {
			return fmt.Sprintf("太棒啦！你把《%s》完整背出来了，今天的古诗打卡成功！", s.Title), matched, true
		}
		return fmt.Sprintf("背得真好，已经背到第%d句，共%d句。再接着背下一句吧！", matched, len(s.Lines)), matched, false
	}
	return "我听到你说了。还没对上下一句，再试着慢慢背一遍；需要帮助时说提示。", s.NextLine, false
}

func poemHint(s *poemSession) string {
	if s.NextLine >= len(s.Lines) {
		return "所有诗句都背过啦，可以说我背完了。"
	}
	runes := []rune(s.Lines[s.NextLine])
	prefix := string(runes[:min(2, len(runes))])
	return fmt.Sprintf("下一句是第%d句，开头是：%s。想一想，再试着背出来。", s.NextLine+1, prefix)
}

func normalizePoem(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPunct(r) || unicode.IsSpace(r) || unicode.IsSymbol(r) {
			return -1
		}
		return r
	}, s)
}

func snapshotPoem(s *poemSession, after uint64) poemSnapshot {
	events := make([]poemEvent, 0)
	for _, e := range s.Events {
		if e.ID > after {
			events = append(events, e)
		}
	}
	return poemSnapshot{
		ID: s.ID, Title: s.Title, Author: s.Author, State: s.State,
		NextLine: s.NextLine, Total: len(s.Lines), Error: s.Error,
		Events: events, UpdatedAt: s.UpdatedAt,
	}
}

func (m *poemSessions) snapshot(id string, after uint64) (poemSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || m.active.ID != id {
		return poemSnapshot{}, false
	}
	return snapshotPoem(m.active, after), true
}

func (m *poemSessions) stop(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || m.active.ID != id || (m.active.State != "listening" && m.active.State != "error") {
		return false
	}
	m.active.State = "stopped"
	m.active.UpdatedAt = time.Now().Unix()
	return true
}

func parseEventCursor(s string) uint64 {
	var n uint64
	_, _ = fmt.Sscan(s, &n)
	return n
}

func (s *Server) handlePoemStart(w http.ResponseWriter, r *http.Request) {
	if s.poem == nil {
		writeErr(w, http.StatusServiceUnavailable, "古诗课堂未配置小爱音箱 TTS")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var req poemStartReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	snap, err := s.poem.start(req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errPoemBusy) {
			status = http.StatusConflict
		}
		writeErr(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Server) handlePoemSession(w http.ResponseWriter, r *http.Request) {
	if s.poem == nil {
		writeErr(w, http.StatusServiceUnavailable, "古诗课堂未配置")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, "id 必填")
		return
	}
	snap, ok := s.poem.snapshot(id, parseEventCursor(r.URL.Query().Get("after")))
	if !ok {
		writeErr(w, http.StatusNotFound, "古诗课堂会话不存在或已被新的课堂替换")
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handlePoemStop(w http.ResponseWriter, r *http.Request) {
	if s.poem == nil {
		writeErr(w, http.StatusServiceUnavailable, "古诗课堂未配置")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if !s.poem.stop(strings.TrimSpace(req.ID)) {
		writeErr(w, http.StatusConflict, "课堂不在可停止状态")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
