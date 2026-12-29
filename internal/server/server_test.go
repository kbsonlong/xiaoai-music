package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/arbiter"
	"github.com/kbsonlong/xiaoai-music/internal/library"
	"github.com/kbsonlong/xiaoai-music/internal/mina"
	"github.com/kbsonlong/xiaoai-music/internal/model"
	"github.com/kbsonlong/xiaoai-music/internal/source"
	"github.com/kbsonlong/xiaoai-music/internal/voice"
)

// ---- 测试桩 ----

// stubSpeaker 记录音箱操作序列（对齐 arbiter 包测试风格）。
type stubSpeaker struct {
	mu      sync.Mutex
	ops     []string // "volume:<n>" / "play:<url>" / "pause" / "stop"
	st      mina.PlayStatus
	playErr error
}

func (s *stubSpeaker) PlayURL(u string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.playErr != nil {
		s.ops = append(s.ops, "playerr")
		return s.playErr
	}
	s.ops = append(s.ops, "play:"+u)
	return nil
}

func (s *stubSpeaker) Status() (*mina.PlayStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	return &st, nil
}

// opCount 返回已记录操作数（锁内读：arbiter goroutine 并发 append 中）。
func (s *stubSpeaker) opCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ops)
}

// setPlayErr 锁内改写推流错误（PlayURL 可能正被 arbiter goroutine 并发读）。
func (s *stubSpeaker) setPlayErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.playErr = err
}

func (s *stubSpeaker) SetVolume(v int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, fmt.Sprintf("volume:%d", v))
	return nil
}

func (s *stubSpeaker) Pause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, "pause")
	return nil
}

func (s *stubSpeaker) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, "stop")
	return nil
}

func (s *stubSpeaker) hasOp(prefix, arg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, op := range s.ops {
		if arg == "" {
			if op == prefix {
				return true
			}
			continue
		}
		if len(op) > len(prefix) && op[:len(prefix)] == prefix && op[len(prefix):] == arg {
			return true
		}
	}
	return false
}

// waitOps 轮询直到 cond 成立（推流链路异步，必须等待而非 sleep）。
func waitOps(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", what)
}

// stubNet 是 source.Source 的在线源测试桩。
type stubNet struct {
	mu     sync.Mutex
	tracks []model.Track
	urls   map[string]string // trackID → streamURL
	errs   map[string]error  // trackID → StreamURL 失败
	surl   map[string]int    // trackID → StreamURL 调用次数
}

func (n *stubNet) Search(_ context.Context, _ string) ([]model.Track, error) {
	return n.tracks, nil
}

func (n *stubNet) StreamURL(_ context.Context, t model.Track) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.surl[t.ID]++
	if err, ok := n.errs[t.ID]; ok {
		return "", err
	}
	return n.urls[t.ID], nil
}

func (n *stubNet) calls(id string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.surl[id]
}

// harness 组齐 lib+net+failcache+arbiter+controller+httptest。
type harness struct {
	t   *testing.T
	sp  *stubSpeaker
	net *stubNet
	lib *library.Library
	fc  *source.FailCache
	ctl *Controller
	ts  *httptest.Server
	arb *arbiter.Arbiter
	tmp string
	srv *Server // 与 ts 同源的 Server（测试注入 QRLogin 桩用）
}

func newHarness(t *testing.T, net *stubNet, vol int) *harness {
	t.Helper()
	tmp := t.TempDir()
	// 铺两首本地歌：晴天.mp3（免转码）+ 七里香.flac（需转码）。
	writeFake := func(name string) {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFake("晴天.mp3")
	writeFake("七里香.flac")
	lib, err := library.New(tmp)
	if err != nil {
		t.Fatal(err)
	}
	sp := &stubSpeaker{}
	arb := arbiter.New(sp, -1, 10*time.Second) // 长轮询周期：测试期间不触发曲终轮询
	arb.Start()
	t.Cleanup(arb.Close)
	fc := source.NewFailCache(time.Now)
	if net == nil {
		net = &stubNet{}
	}
	res := NewResolver(lib, net, fc, "http://pub.example:1")
	ctl := NewController(arb, res, vol, nil)
	ctl.Start()
	t.Cleanup(ctl.Close)
	svr := New(ctl, lib, arb) // 暴露 Server：扫码登录测试用 SetQRLogin 注入桩
	ts := httptest.NewServer(svr.Handler())
	t.Cleanup(ts.Close)
	h := &harness{t: t, sp: sp, net: net, lib: lib, fc: fc, ctl: ctl, ts: ts, arb: arb, tmp: tmp, srv: svr}
	return h
}

// post 向测试服务器发 JSON POST 并返回响应。
func (h *harness) post(path, body string) (int, string) {
	h.t.Helper()
	req := httptest.NewRequest("POST", path, bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ts.Config.Handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (h *harness) get(path string) (int, string) {
	h.t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	rec := httptest.NewRecorder()
	h.ts.Config.Handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// 本地优先：query 命中 mp3（免转码）应推 PublicBase+/audio/ 转义后的 URL，
// 不碰在线源。
func TestResolveLocalPreferred(t *testing.T) {
	h := newHarness(t, nil, 15)
	code, body := h.post("/api/play", `{"query":"晴天","now":true}`)
	if code != 200 {
		t.Fatalf("POST /api/play 应 200，实际 %d: %s", code, body)
	}
	want := "play:http://pub.example:1/audio/" + urlPathEscape("晴天.mp3")
	waitOps(t, func() bool { return h.sp.hasOp("play:", want[len("play:"):]) }, "应推流本地 mp3")
	if n := h.net.calls(""); n != 0 {
		t.Fatalf("本地命中不应走在线源")
	}
}

// 本地多命中时优先 NeedsTranscode=false。
func TestResolveLocalPrefersNoTranscode(t *testing.T) {
	h := newHarness(t, nil, 15)
	// 「七里香」两条命中：flac 需转码、再铺一首同名 mp3。
	if err := os.WriteFile(filepath.Join(h.tmp, "七里香2.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, _ := library.New(h.tmp)
	// 重建 Resolver 指向新曲库（harness 的 lib 已扫描旧快照）。
	h.ctl.res = NewResolver(lib, h.net, h.fc, "http://pub.example:1")
	h.post("/api/play", `{"query":"七里香","now":true}`)
	waitOps(t, func() bool {
		return h.sp.hasOp("play:", "http://pub.example:1/audio/"+urlPathEscape("七里香2.mp3"))
	}, "应优先推免转码的 mp3")
}

// 本地无命中走在线；取链失败 Mark 并换下一候选；Blocked 不再发起请求。
func TestResolveOnlineFallbackAndFailCache(t *testing.T) {
	net := &stubNet{
		tracks: []model.Track{
			{ID: "1", Title: "废歌", Source: "netease"},
			{ID: "2", Title: "好歌", Source: "netease"},
		},
		errs: map[string]error{"1": errors.New("无版权")},
		urls: map[string]string{"2": "http://stream/2"},
		surl: map[string]int{},
	}
	// 用空目录曲库保证本地无命中。
	empty := t.TempDir()
	lib, err := library.New(empty)
	if err != nil {
		t.Fatal(err)
	}
	sp := &stubSpeaker{}
	arb := arbiter.New(sp, -1, 10*time.Second)
	arb.Start()
	defer arb.Close()
	fc := source.NewFailCache(time.Now)
	ctl := NewController(arb, NewResolver(lib, net, fc, "http://pub.example:1"), 15, nil)
	ctl.Start()
	defer ctl.Close()

	if err := ctl.Play(context.Background(), "好歌", true); err != nil {
		t.Fatalf("在线兜底应成功: %v", err)
	}
	waitOps(t, func() bool { return sp.hasOp("play:", "http://stream/2") }, "应推在线直链")
	if net.calls("1") != 1 {
		t.Fatalf("废歌应恰好取链 1 次，实际 %d", net.calls("1"))
	}
	if !fc.Blocked("1") {
		t.Fatal("取链失败应 Mark 进 FailCache")
	}

	// 第二次解析：废歌被跳过，不再发起取链。
	if err := ctl.Play(context.Background(), "好歌", true); err != nil {
		t.Fatalf("二次解析应成功: %v", err)
	}
	if n := net.calls("1"); n != 1 {
		t.Fatalf("Blocked 废歌不应再取链，实际 %d 次", n)
	}
}

// 全部失败 → ErrNoPlayableSource（HTTP 层 404）。
func TestResolveNoSource(t *testing.T) {
	h := newHarness(t, &stubNet{surl: map[string]int{}}, 15)
	code, body := h.post("/api/play", `{"query":"不存在的歌","now":true}`)
	if code != 404 {
		t.Fatalf("无可播源应 404，实际 %d: %s", code, body)
	}
	if !contains(body, `"error"`) {
		t.Fatalf("错误响应应为 JSON error 格式: %s", body)
	}
}

// 端到端：/api/play now=true → PlayNow 打断；now=false → Enqueue（空闲自动播）。
func TestPlayAPINowAndEnqueue(t *testing.T) {
	h := newHarness(t, nil, 15)

	// now=true：应立即播
	code, _ := h.post("/api/play", `{"query":"晴天","now":true}`)
	if code != 200 {
		t.Fatalf("now=true 应 200")
	}
	waitOps(t, func() bool { return h.sp.hasOp("play:", "http://pub.example:1/audio/"+urlPathEscape("晴天.mp3")) }, "now=true 应推流")

	// now=false：正在播时入队，不推流
	code, _ = h.post("/api/play", `{"query":"七里香","now":false}`)
	if code != 200 {
		t.Fatalf("now=false 应 200")
	}
	time.Sleep(30 * time.Millisecond)
	if n := len(h.sp.ops); n != 1 {
		t.Fatalf("正在播时 enqueue 不应立即推流，ops=%v", h.sp.ops)
	}
	_, body := h.get("/api/status")
	if !contains(body, `"queue":[{"id"`) {
		t.Fatalf("status 应透出队列: %s", body)
	}
}

// pause/resume/skip 端点 → 音箱调用链。
func TestControlEndpoints(t *testing.T) {
	h := newHarness(t, nil, 15)
	h.post("/api/play", `{"query":"晴天","now":true}`)
	waitOps(t, func() bool { return h.sp.hasOp("play:", "http://pub.example:1/audio/"+urlPathEscape("晴天.mp3")) }, "应先播")

	if code, _ := h.post("/api/pause", `{}`); code != 200 {
		t.Fatal("pause 应 200")
	}
	waitOps(t, func() bool { return h.sp.hasOp("pause", "") }, "应调用 pause")

	if code, _ := h.post("/api/resume", `{}`); code != 200 {
		t.Fatal("resume 应 200")
	}
	waitOps(t, func() bool {
		return h.sp.hasOp("play:", "http://pub.example:1/audio/"+urlPathEscape("晴天.mp3")) && h.sp.opCount() >= 3
	}, "resume 应重推流")

	if code, _ := h.post("/api/skip", `{}`); code != 200 {
		t.Fatal("skip 应 200")
	}
	waitOps(t, func() bool { return h.sp.hasOp("stop", "") }, "skip 应停当前曲")
}

// status 透出 lastErr：推流失败可见。
func TestStatusLastErr(t *testing.T) {
	h := newHarness(t, nil, 15)
	h.sp.setPlayErr(errors.New("音箱拒绝"))
	code, body := h.post("/api/play", `{"query":"晴天","now":true}`)
	if code != 200 {
		t.Fatalf("推流失败不回滚 HTTP 结果（已交给 arbiter）: %d %s", code, body)
	}
	waitOps(t, func() bool {
		_, b := h.get("/api/status")
		return contains(b, `"lastErr":"`)
	}, "status 应透出 lastErr")
	h.sp.setPlayErr(nil)
}

// trackId 点播：精确命中本地曲目推流；未知 ID 404。
func TestPlayByTrackID(t *testing.T) {
	h := newHarness(t, nil, 15)
	var id string
	for _, tr := range h.lib.Tracks() {
		if strings.HasSuffix(tr.Path, "晴天.mp3") {
			id = tr.ID
			break
		}
	}
	if id == "" {
		t.Fatal("曲库中未找到晴天.mp3")
	}
	body := fmt.Sprintf(`{"trackId":%q,"now":true}`, id)
	if code, _ := h.post("/api/play", body); code != 200 {
		t.Fatal("trackId 点播应 200")
	}
	waitOps(t, func() bool {
		return h.sp.hasOp("play:", "http://pub.example:1/audio/"+urlPathEscape("晴天.mp3"))
	}, "trackId 应精确推流本地曲目")
	if code, _ := h.post("/api/play", `{"trackId":"no-such","now":true}`); code != 404 {
		t.Fatal("未知 trackId 应 404")
	}
}

// 回归（2026-12-28）：Close 在未 Start 时不得永久阻塞 <-c.done。
func TestControllerCloseBeforeStart(t *testing.T) {
	h := newHarness(t, nil, 15)
	ctl := NewController(h.arb, nil, 15, nil) // 故意不 Start（nil resolver 安全：Close 路径不触 Play）
	done := make(chan struct{})
	go func() { ctl.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() 在未 Start 时永久阻塞")
	}
	// Start 后再 Close 的常规路径不受影响。
	ctl = NewController(h.arb, nil, 15, nil)
	ctl.Start()
	ctl.Close()
}

// rescan 端点 + 校验响应。
func TestRescan(t *testing.T) {
	h := newHarness(t, nil, 15)
	if err := os.WriteFile(filepath.Join(h.tmp, "new.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body := h.post("/api/library/rescan", `{}`)
	if code != 200 || !contains(body, `"tracks":3`) {
		t.Fatalf("rescan 应 200 且报告 3 首: %d %s", code, body)
	}
}

// 请求校验：坏 JSON / 空 query → 400。
func TestPlayValidation(t *testing.T) {
	h := newHarness(t, nil, 15)
	if code, _ := h.post("/api/play", `{bad`); code != 400 {
		t.Fatal("坏 JSON 应 400")
	}
	if code, _ := h.post("/api/play", `{"query":"","now":true}`); code != 400 {
		t.Fatal("空 query 应 400")
	}
}

// 语音指令经 Dispatch（异步队列）→ 与 HTTP 同链路。
func TestVoiceDispatchEndToEnd(t *testing.T) {
	h := newHarness(t, nil, 20)
	h.ctl.Dispatch(voice.Command{Action: voice.ActionPlay, Arg: "晴天"})
	waitOps(t, func() bool { return h.sp.hasOp("play:", "http://pub.example:1/audio/"+urlPathEscape("晴天.mp3")) }, "语音 play 应推流")

	h.ctl.Dispatch(voice.Command{Action: voice.ActionVolumeSet, Arg: "66"})
	waitOps(t, func() bool { return h.sp.hasOp("volume:66", "") }, "语音音量设定应到音箱")

	h.ctl.Dispatch(voice.Command{Action: voice.ActionVolumeUp, Arg: ""})
	waitOps(t, func() bool { return h.sp.hasOp("volume:76", "") }, "调大应 +10")
	if v := h.ctl.Volume(); v != 76 {
		t.Fatalf("进程音量应为 76，实际 %d", v)
	}

	h.ctl.Dispatch(voice.Command{Action: voice.ActionVolumeDown, Arg: ""})
	waitOps(t, func() bool { return h.sp.hasOp("volume:66", "") }, "调小应 -10")

	h.ctl.Dispatch(voice.Command{Action: voice.ActionPause, Arg: ""})
	waitOps(t, func() bool { return h.sp.hasOp("pause", "") }, "语音暂停应到音箱")

	h.ctl.Dispatch(voice.Command{Action: voice.ActionResume, Arg: ""})
	h.ctl.Dispatch(voice.Command{Action: voice.ActionSkip, Arg: ""})
	waitOps(t, func() bool { return h.sp.hasOp("stop", "") }, "语音跳过应停当前曲")

	if _, body := h.get("/api/status"); !contains(body, `"volume":66`) {
		t.Fatalf("status 应透出统一音量 66: %s", body)
	}
}

// ---- 小工具 ----
// 测试期望值与 Resolver 用同一个 url.PathEscape，保证转义语义单一来源。
func urlPathEscape(s string) string { return url.PathEscape(s) }

func contains(s, sub string) bool { return strings.Contains(s, sub) }

// /api/search：本地+在线候选合并（Task 17 Web UI 搜索框用），
// 本地命中在前、在线在后；空 q → 400。
func TestSearchEndpoint(t *testing.T) {
	h := newHarness(t, &stubNet{
		tracks: []model.Track{
			{ID: "9", Title: "晴天 Live", Artist: "在线歌手", Source: "netease"},
		},
		surl: map[string]int{},
	}, 15)

	code, body := h.get("/api/search?q=" + urlPathEscape("晴天"))
	if code != 200 {
		t.Fatalf("GET /api/search 应 200，实际 %d: %s", code, body)
	}
	var got struct {
		Results []trackBrief `json:"results"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("响应应合法 JSON: %v", err)
	}
	if len(got.Results) < 2 {
		t.Fatalf("应含本地+在线至少 2 条候选: %s", body)
	}
	if got.Results[0].Source != "local" || got.Results[0].Title != "晴天" {
		t.Fatalf("本地命中应排最前: %+v", got.Results[0])
	}
	last := got.Results[len(got.Results)-1]
	if last.Source != "netease" || last.ID != "9" {
		t.Fatalf("在线候选应附后: %+v", last)
	}

	// 空 q → 400
	if code, body := h.get("/api/search?q="); code != 400 || !contains(body, "error") {
		t.Fatalf("空 q 应 400+error，实际 %d: %s", code, body)
	}
}

// POST /api/volume：delta 相对增减与 volume 绝对设置（Web UI 音量按钮）。
func TestVolumeEndpoint(t *testing.T) {
	h := newHarness(t, &stubNet{surl: map[string]int{}}, 15) // 初始音量 15

	code, body := h.post("/api/volume", `{"delta":10}`)
	if code != 200 || !contains(body, `"volume":25`) {
		t.Fatalf("delta=10 应得 volume=25，实际 %d: %s", code, body)
	}
	code, body = h.post("/api/volume", `{"volume":0}`)
	if code != 200 || !contains(body, `"volume":0`) {
		t.Fatalf("volume=0 应得 volume=0，实际 %d: %s", code, body)
	}
	// 两个都对时 volume（绝对值）优先
	code, body = h.post("/api/volume", `{"volume":50,"delta":10}`)
	if code != 200 || !contains(body, `"volume":50`) {
		t.Fatalf("volume 与 delta 同给应 volume 优先，实际 %d: %s", code, body)
	}
	// 缺字段 / 坏 JSON → 400
	if code, body := h.post("/api/volume", `{}`); code != 400 {
		t.Fatalf("空体应 400，实际 %d: %s", code, body)
	}
	if code, body := h.post("/api/volume", `not-json`); code != 400 {
		t.Fatalf("坏 JSON 应 400，实际 %d: %s", code, body)
	}
}

// ---- 扫码登录端点（Task 19+，用户指令提前自 v2） ----

// stubQR 实现 QRLogin（无网络）：固定 QRStart + 状态序列 + 可变会话。
type stubQR struct {
	mu       sync.Mutex
	start    *mina.QRStart
	states   []mina.QRStatus // 顺序返回，末尾状态驻留
	i        int
	session  *mina.Session
	devices  []mina.Device
	selected *mina.Device
}

func (s *stubQR) StartQRLogin() (*mina.QRStart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.start, nil
}

func (s *stubQR) PollQRLogin() mina.QRStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.states) == 0 {
		return mina.QRStatus{State: mina.QRWaiting}
	}
	if s.i >= len(s.states) {
		s.i = len(s.states) - 1 // 驻留最后状态，避免越界
	}
	st := s.states[s.i]
	s.i++
	return st
}

func (s *stubQR) Session() *mina.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session
}

func (s *stubQR) SessionFresh() bool {
	sess := s.Session()
	return sess != nil && sess.ServiceToken != "" &&
		time.Now().UnixMilli()-sess.ObtainedAt < mina.TokenLifetimeMs-mina.TokenRefreshMarginMs
}

func (s *stubQR) Devices() ([]mina.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]mina.Device(nil), s.devices...), nil
}

func (s *stubQR) SelectDevice(id string) (*mina.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.devices {
		if s.devices[i].DeviceID == id {
			selected := s.devices[i]
			s.selected = &selected
			return &selected, nil
		}
	}
	return nil, errors.New("设备不存在")
}

func (s *stubQR) SelectedDevice() *mina.Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.selected == nil {
		return nil
	}
	selected := *s.selected
	return &selected
}

// 未注入 QRLogin：两个扫码端点都应 501，status 不带 mina 字段。
// ---- /api/tts（Phase B：Agent 大脑的语音反馈通道）----

// stubTTS 记录 Speak 调用并可注入错误（实现 PoemTTS）。
type stubTTS struct {
	mu    sync.Mutex
	texts []string
	err   error
}

func (s *stubTTS) Speak(_ context.Context, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.texts = append(s.texts, text)
	return nil
}

func TestTTSAPI(t *testing.T) {
	h := newHarness(t, nil, 15)

	// 未配置 TTS → 503。
	if code, _ := h.post("/api/tts", `{"text":"你好"}`); code != 503 {
		t.Fatalf("未配置 TTS 应 503, got %d", code)
	}

	stub := &stubTTS{}
	h.srv.SetPoemTTS(stub)

	// 正常播报。
	code, body := h.post("/api/tts", `{"text":"现在是测试模式"}`)
	if code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("播报应 200, got %d %s", code, body)
	}
	stub.mu.Lock()
	got := append([]string(nil), stub.texts...)
	stub.mu.Unlock()
	if len(got) != 1 || got[0] != "现在是测试模式" {
		t.Fatalf("TTS 收到 %+v", got)
	}

	// 空文本 → 400。
	if code, _ := h.post("/api/tts", `{"text":"   "}`); code != 400 {
		t.Fatalf("空文本应 400, got %d", code)
	}
	// 非法 JSON → 400。
	if code, _ := h.post("/api/tts", `{`); code != 400 {
		t.Fatalf("非法 JSON 应 400, got %d", code)
	}
	// 超长文本 → 400（上限 200 rune）。
	if code, _ := h.post("/api/tts", `{"text":"`+strings.Repeat("好", 201)+`"}`); code != 400 {
		t.Fatalf("超长文本应 400, got %d", code)
	}

	// TTS 失败 → 502。
	stub.mu.Lock()
	stub.err = errors.New("miplay down")
	stub.mu.Unlock()
	if code, _ := h.post("/api/tts", `{"text":"会失败吗"}`); code != 502 {
		t.Fatalf("TTS 失败应 502, got %d", code)
	}
}

// 未注入 QRLogin：两个扫码端点都应 501，status 不带 mina 字段。
func TestQREndpointsUnavailable(t *testing.T) {
	h := newHarness(t, &stubNet{surl: map[string]int{}}, 15)
	if code, body := h.post("/api/login/qr/start", ""); code != 501 {
		t.Fatalf("未注入引擎的 start 应 501，实际 %d: %s", code, body)
	}
	if code, body := h.get("/api/login/qr/status"); code != 501 {
		t.Fatalf("未注入引擎的 status 应 501，实际 %d: %s", code, body)
	}
	if _, body := h.get("/api/status"); strings.Contains(body, `"mina"`) {
		t.Fatalf("未注入引擎时 status 不应带 mina 字段: %s", body)
	}
}

// 注入桩：start 返回二维码字段；status 按序列 waiting→done；mina 字段
// 随新鲜会话从 none 翻转为 ok（UI 卡片显示/隐藏依据）。
func TestQREndpointsFlow(t *testing.T) {
	h := newHarness(t, &stubNet{surl: map[string]int{}}, 15)
	qr := &stubQR{
		start: &mina.QRStart{QRImage: "data:image/png;base64,AAAA", LoginURL: "https://account.xiaomi.com/qr", ExpiresInSec: 180},
		states: []mina.QRStatus{
			{State: mina.QRWaiting},
			{State: mina.QRDone},
		},
	}
	h.srv.SetQRLogin(qr)

	// 1) start：QRImage/LoginURL/ExpiresInSec 原样透出
	code, body := h.post("/api/login/qr/start", "")
	if code != 200 {
		t.Fatalf("start 应 200，实际 %d: %s", code, body)
	}
	var started struct {
		QRImage      string `json:"qrImage"`
		LoginURL     string `json:"loginUrl"`
		ExpiresInSec int    `json:"expiresInSec"`
	}
	if err := json.Unmarshal([]byte(body), &started); err != nil {
		t.Fatalf("start 响应解析失败: %v (%s)", err, body)
	}
	if started.QRImage != qr.start.QRImage || started.LoginURL != qr.start.LoginURL || started.ExpiresInSec != 180 {
		t.Fatalf("start 字段透传不符: %+v", started)
	}

	// 2) 未登录 → status.mina = none
	if _, body := h.get("/api/status"); !strings.Contains(body, `"mina":"none"`) {
		t.Fatalf("无会话时 status.mina 应为 none: %s", body)
	}

	// 3) 轮询：第一次 waiting，第二次 done（长轮询在桩里立即返回）
	for i, want := range []string{"waiting", "done"} {
		code, body := h.get("/api/login/qr/status")
		if code != 200 || !strings.Contains(body, `"state":"`+want+`"`) {
			t.Fatalf("第 %d 次轮询应 %s，实际 %d: %s", i+1, want, code, body)
		}
	}

	// 4) 模拟扫码成功（引擎换 token 落盘后会话有效）→ mina = ok
	qr.mu.Lock()
	qr.session = &mina.Session{UserID: "123", ServiceToken: "test-token", ObtainedAt: time.Now().UnixMilli()}
	qr.mu.Unlock()
	if _, body := h.get("/api/status"); !strings.Contains(body, `"mina":"ok"`) {
		t.Fatalf("有会话后 status.mina 应为 ok: %s", body)
	}
}

// failed 状态必须透出 error 字段（前端展示失败原因）。
func TestQRPollFailedSurfacesError(t *testing.T) {
	h := newHarness(t, &stubNet{surl: map[string]int{}}, 15)
	h.srv.SetQRLogin(&stubQR{states: []mina.QRStatus{{State: mina.QRFailed, Error: "登录已取消"}}})
	_, body := h.get("/api/login/qr/status")
	if !strings.Contains(body, `"state":"failed"`) || !strings.Contains(body, "登录已取消") {
		t.Fatalf("failed 应透出 error，实际: %s", body)
	}
}
