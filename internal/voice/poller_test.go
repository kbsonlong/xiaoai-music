package voice

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// 黄金样本：对话记录 API 响应（对齐 miservice 的 get_de_record 结构）。
// data.get_de_record[] 内 query=用户语音指令，time=秒级 Unix 时间戳，最新在前。
const goldenConversationJSON = `{
  "code": 0,
  "message": "Success",
  "data": {
    "get_de_record": [
      {"query": "播放歌曲晴天", "time": 1798500005, "answer": "好的"},
      {"query": "今天天气怎么样", "time": 1798500000, "answer": "晴"},
      {"query": "下一首", "time": 1798499995, "answer": "好的"}
    ]
  }
}`

// TestFetchConversationParse：HTTP 层经 httptest 桩验证——
// 请求参数（hardware/uid/limit）、Cookie 头、黄金样本解析出的记录。
func TestFetchConversationParse(t *testing.T) {
	var gotPath, gotCookie, gotUA string
	var gotHardware, gotUID, gotLimit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotCookie = r.Header.Get("Cookie")
		gotUA = r.Header.Get("User-Agent")
		q := r.URL.Query()
		gotHardware, gotUID, gotLimit = q.Get("hardware"), q.Get("uid"), q.Get("limit")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(goldenConversationJSON))
	}))
	defer srv.Close()

	ep := &ConversationEndpoint{
		BaseURL:  srv.URL,
		Hardware: "L15A",
		DeviceID: "123456",
		Cookie:   func() (string, error) { return "userId=8888; serviceToken=ST", nil },
	}
	records, err := ep.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	if gotPath != "/device_profile/v2/conversation" {
		t.Errorf("路径 = %q", gotPath)
	}
	if gotHardware != "L15A" || gotUID != "123456" || gotLimit != "10" {
		t.Errorf("查询参数 = %s/%s/%s, 期望 L15A/123456/10", gotHardware, gotUID, gotLimit)
	}
	if gotCookie != "userId=8888; serviceToken=ST" {
		t.Errorf("Cookie 头 = %q", gotCookie)
	}
	if gotUA == "" {
		t.Error("缺 User-Agent（应仿米家 App）")
	}

	if len(records) != 3 {
		t.Fatalf("解析出 %d 条记录, 期望 3", len(records))
	}
	if records[0] != (Record{Query: "播放歌曲晴天", Time: 1798500005}) {
		t.Errorf("第一条 = %+v", records[0])
	}
	if records[2].Query != "下一首" {
		t.Errorf("第三条 = %+v", records[2])
	}
}

// Cookie 出错时 Fetch 必须失败，不得裸发请求。
func TestFetchCookieError(t *testing.T) {
	ep := &ConversationEndpoint{
		BaseURL:  "http://127.0.0.1:1", // 不会真的访问到
		Hardware: "L15A",
		DeviceID: "1",
		Cookie:   func() (string, error) { return "", fmt.Errorf("token 失效") },
	}
	if _, err := ep.Fetch(context.Background()); err == nil {
		t.Fatal("Cookie 出错应返回错误")
	}
}

// fakeFetcher：测试轮询循环的可注入桩。
type fakeFetcher struct {
	mu      sync.Mutex
	records []Record
	err     error
	calls   int
}

func (f *fakeFetcher) Fetch(context.Context) ([]Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.records, nil
}

func (f *fakeFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// TestPollerAgentHookOnlyOnUnmatched 校验 agent 钩子只收未识别记录，
// 且已识别指令不触发、游标去重对 agent 同样生效。
func TestPollerAgentHookOnlyOnUnmatched(t *testing.T) {
	f := &fakeFetcher{records: []Record{ // 约定：最新在前
		{Query: "小", Time: 2002},       // 未识别（碎片）→ agent（过滤责任在 Hook 侧）
		{Query: "今天天气怎么样", Time: 2001}, // 未识别 → agent
		{Query: "播放歌曲晴天", Time: 2000},  // 已识别 → handler
	}}
	var mu sync.Mutex
	var dispatched []Command
	var agentTexts []string
	p := NewPoller(
		WithFetcher(f),
		WithInterval(10*time.Millisecond),
		WithHandler(func(c Command) {
			mu.Lock()
			dispatched = append(dispatched, c)
			mu.Unlock()
		}),
		WithAgentHook(func(r Record) {
			mu.Lock()
			agentTexts = append(agentTexts, r.Query)
			mu.Unlock()
		}),
	)
	p.Start()
	defer p.Close()

	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(dispatched) == 1 && len(agentTexts) == 2
	})
	mu.Lock()
	defer mu.Unlock()
	if dispatched[0] != (Command{Action: ActionPlay, Arg: "晴天"}) {
		t.Fatalf("handler 触发不符: %+v", dispatched)
	}
	if agentTexts[0] != "今天天气怎么样" || agentTexts[1] != "小" {
		t.Fatalf("agent 钩子触发不符: %+v", agentTexts)
	}

	// 重复旧记录（含未识别句）不得再次触发 agent。
	f.mu.Lock()
	f.records = []Record{{Query: "今天天气怎么样", Time: 2001}}
	f.mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	if len(agentTexts) != 2 {
		t.Fatalf("agent 游标去重失败: %+v", agentTexts)
	}
}

// TestPollerCursorNoRepeat：黄金样本轮询两轮，同一批记录只触发一次；
// 新记录到达后仅新指令触发，旧指令不重复。
func TestPollerCursorNoRepeat(t *testing.T) {
	f := &fakeFetcher{records: []Record{
		{Query: "播放歌曲晴天", Time: 1005},
		{Query: "今天天气怎么样", Time: 1000},
	}}
	var dispatched []Command
	var mu sync.Mutex
	onCommand := func(c Command) {
		mu.Lock()
		dispatched = append(dispatched, c)
		mu.Unlock()
	}

	p := NewPoller(WithFetcher(f), WithInterval(10*time.Millisecond), WithHandler(onCommand))
	p.Start()

	// 等第一轮触发完成（播放歌曲晴天 命中 play；天气句不命中指令）
	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(dispatched) == 1
	})
	mu.Lock()
	if len(dispatched) != 1 || dispatched[0] != (Command{Action: ActionPlay, Arg: "晴天"}) {
		got := dispatched
		mu.Unlock()
		t.Fatalf("第一轮触发 = %+v, 期望仅 [play:晴天]", got)
	}
	mu.Unlock()

	// 再等几轮：同一批记录不得重复触发
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	n := len(dispatched)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("游标去重失败：重复触发，共 %d 次", n)
	}

	// 追加一条新记录（新指令 + 一条重复旧指令），只应触发新指令
	f.mu.Lock()
	f.records = []Record{
		{Query: "暂停", Time: 1010},
		{Query: "播放歌曲晴天", Time: 1005},
		{Query: "今天天气怎么样", Time: 1000},
	}
	f.mu.Unlock()
	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(dispatched) == 2
	})
	mu.Lock()
	defer mu.Unlock()
	if dispatched[1] != (Command{Action: ActionPause}) {
		t.Fatalf("第二轮触发 = %+v, 期望 [pause]", dispatched[1:])
	}
	p.Close()
}

// TestPollerNonCommandUpdatesCursor：新记录即使不是指令，也要推进游标，
// 防止之后同时间戳的重复 query 被再次触发。
func TestPollerNonCommandUpdatesCursor(t *testing.T) {
	f := &fakeFetcher{records: []Record{{Query: "今天天气怎么样", Time: 500}}}
	var calls int
	var mu sync.Mutex
	p := NewPoller(WithFetcher(f), WithInterval(10*time.Millisecond),
		WithHandler(func(Command) { mu.Lock(); calls++; mu.Unlock() }))
	p.Start()
	time.Sleep(60 * time.Millisecond)
	p.Close()
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("非指令不应触发, 实际 %d 次", calls)
	}
}

// TestPollerBackoffOnFailure：连续失败时指数退避——相同时间内调用次数
// 显著少于无失败情形；恢复成功后退避重置。
func TestPollerBackoffOnFailure(t *testing.T) {
	f := &fakeFetcher{err: fmt.Errorf("网络错误")}
	p := NewPoller(WithFetcher(f), WithInterval(20*time.Millisecond), WithHandler(func(Command) {}))
	p.Start()
	time.Sleep(100 * time.Millisecond)
	p.Close()
	calls := f.callCount()
	// 20ms 间隔 + 指数退避（40/80/160...），100ms 内应远少于无退避的 ~5 次
	if calls > 3 {
		t.Fatalf("退避未生效：100ms 内调用 %d 次", calls)
	}

	// 恢复成功后退避重置：再次 Start 且成功率恢复，可正常轮询
	f.mu.Lock()
	f.err = nil
	f.records = []Record{{Query: "暂停", Time: 1}}
	f.mu.Unlock()
	c0 := f.callCount()
	p = NewPoller(WithFetcher(f), WithInterval(10*time.Millisecond), WithHandler(func(Command) {}))
	p.Start()
	waitFor(t, 2*time.Second, func() bool { return f.callCount() >= c0+2 })
	p.Close()
}

// TestBackoffDelay：退避序列为 1x/2x/4x/8x 封顶。
func TestBackoffDelay(t *testing.T) {
	base := 3 * time.Second
	cases := []struct{ fails, want int }{{0, 3}, {1, 6}, {2, 12}, {3, 24}, {4, 24}, {10, 24}}
	for _, c := range cases {
		if got := backoffDelay(c.fails, base); got != time.Duration(c.want)*time.Second {
			t.Errorf("backoffDelay(%d) = %v, 期望 %vs", c.fails, got, c.want)
		}
	}
}

// TestPollerCloseNoLeak：Close 后轮询 goroutine 退出（done 可读，不悬挂）。
func TestPollerCloseNoLeak(t *testing.T) {
	f := &fakeFetcher{}
	p := NewPoller(WithFetcher(f), WithInterval(10*time.Millisecond), WithHandler(func(Command) {}))
	p.Start()
	time.Sleep(30 * time.Millisecond)
	done := p.Close() // 返回 done 通道语义：Close 内部已等待，这里再验证不阻塞
	select {
	case <-done:
	default:
		t.Fatal("Close 返回后 done 应已关闭")
	}
	// 重复 Close 安全
	p.Close()
}

// TestPollerCloseBeforeStart：未 Start 就 Close 必须立即返回（回归：
// done 原本只在 loop 里 defer close，未启动就 Close 会 <-p.done 永久阻塞）。
func TestPollerCloseBeforeStart(t *testing.T) {
	p := NewPoller(WithFetcher(&fakeFetcher{}))
	done := make(chan struct{})
	go func() {
		p.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("未 Start 就 Close 应立即返回，实际阻塞")
	}
	// Close 后再 Start 也不得复活已关闭的轮询器（避免二次 close done）
	p.Start()
}

// TestPollerNilHandler：未注入 Handler 时轮询正常运转不 panic
// （goroutine panic 等于进程崩溃，必须有守卫/默认回调）。
func TestPollerNilHandler(t *testing.T) {
	f := &fakeFetcher{records: []Record{{Query: "播放歌曲晴天", Time: 1}}}
	p := NewPoller(WithFetcher(f), WithInterval(10*time.Millisecond)) // 不传 WithHandler
	p.Start()
	time.Sleep(60 * time.Millisecond)
	p.Close()
	if f.callCount() == 0 {
		t.Fatal("轮询应至少执行一次")
	}
}

// TestDefaultHTTPClientHasTimeout：包级默认客户端必须自带超时（回归：
// 曾回落到无超时的 http.DefaultClient，连接悬挂会卡死轮询 goroutine）。
func TestDefaultHTTPClientHasTimeout(t *testing.T) {
	if defaultHTTPClient.Timeout <= 0 {
		t.Fatalf("默认 HTTP 客户端缺超时: %v", defaultHTTPClient.Timeout)
	}
}

// TestFetchCustomClientTimeout：注入的短超时客户端在慢服务端应快速失败
// （验证 HTTP 字段覆写路径真实生效）。
func TestFetchCustomClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
	}))
	defer srv.Close()
	ep := &ConversationEndpoint{
		BaseURL: srv.URL,
		Cookie:  func() (string, error) { return "userId=1; serviceToken=S", nil },
		HTTP:    &http.Client{Timeout: 30 * time.Millisecond},
	}
	if _, err := ep.Fetch(context.Background()); err == nil {
		t.Fatal("慢响应应触发注入客户端的超时错误")
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}
