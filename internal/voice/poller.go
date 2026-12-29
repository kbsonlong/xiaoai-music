package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// TokenProvider 返回当前可用的 Cookie 头（形如
// "userId=...; serviceToken=..."）。由调用方接线（Task 15/16），
// 本包不感知 mina 内部实现。
type TokenProvider func() (cookie string, err error)

// Record 是一条对话记录（黄金样本：data.get_de_record[] 元素）。
type Record struct {
	Query string `json:"query"`
	Time  int64  `json:"time"` // 秒级 Unix 时间戳
}

// Fetcher 抽象对话记录拉取层。返回记录按最新在前排序
// （对齐 miservice 的响应顺序）。
type Fetcher interface {
	Fetch(ctx context.Context) ([]Record, error)
}

// ConversationEndpoint 是对话记录 API 的默认 HTTP 实现
// （userprofile.mina.mi.com，Cookie 鉴权）。
type ConversationEndpoint struct {
	// BaseURL 是服务根地址（默认线上；测试覆写为 httptest 桩地址）。
	BaseURL string
	// Hardware / DeviceID 是目标音箱硬件型号与 uid（拼接查询参数）。
	Hardware string
	DeviceID string
	// Cookie 经 TokenProvider 注入；出错则 Fetch 失败，不裸发请求。
	Cookie TokenProvider
	// Target 动态返回当前选择的音箱；为空时使用 Hardware/DeviceID 固定值。
	Target func() (hardware, deviceID string)
	// HTTP 可注入自定义客户端；UA 仿米家 App。
	HTTP *http.Client
	UA   string
}

// conversationResp 对话记录 API 响应外壳。
type conversationResp struct {
	Data struct {
		GetDeRecord []Record `json:"get_de_record"`
	} `json:"data"`
}

// defaultHTTPClient 是包级默认 HTTP 客户端：带 10s 超时，防止连接悬挂
// 卡死轮询 goroutine。可经 ConversationEndpoint.HTTP 整体覆写。
var defaultHTTPClient = &http.Client{Timeout: 10 * time.Second}

// Fetch 拉取最近 10 条对话记录。
func (e *ConversationEndpoint) Fetch(ctx context.Context) ([]Record, error) {
	if e.Cookie == nil {
		return nil, errors.New("voice: 缺少 TokenProvider")
	}
	cookie, err := e.Cookie()
	if err != nil {
		return nil, fmt.Errorf("voice: 取 cookie: %w", err)
	}
	hardware, deviceID := e.Hardware, e.DeviceID
	if e.Target != nil {
		hardware, deviceID = e.Target()
	}
	if hardware == "" || deviceID == "" {
		return nil, errors.New("voice: 尚未选择目标音箱")
	}
	base := e.BaseURL
	if base == "" {
		base = "https://userprofile.mina.mi.com"
	}
	u := base + "/device_profile/v2/conversation?" + url.Values{
		"source":   {"dialog"},
		"hardware": {hardware},
		"uid":      {deviceID},
		"limit":    {"10"},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", cookie)
	ua := e.UA
	if ua == "" {
		ua = "Android-7.1.1-1.0.0-ONEPLUS A3010-136-0000000000000000 APP/xiaomi.smarthome APPV/62830"
	}
	req.Header.Set("User-Agent", ua)

	client := e.HTTP
	if client == nil {
		client = defaultHTTPClient // 带超时的包级默认，避免 http.DefaultClient 无超时
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("voice: 拉取对话记录: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("voice: 对话记录 HTTP %d: %s", resp.StatusCode, body)
	}
	var cr conversationResp
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		return nil, fmt.Errorf("voice: 解析对话记录: %w", err)
	}
	return cr.Data.GetDeRecord, nil
}

type Handler func(Command)

// AgentHook 消费 Parser 未识别的对话文本（Phase B：转发给 Hermes 大脑）。
// 实现必须快速返回（内部自行异步），不得阻塞轮询 goroutine。
type AgentHook func(Record)

// RecordHandler 消费一条新对话记录。返回 true 时本条记录不会再被
// Parser 当成常规点歌/控制指令执行（如古诗背诵期间避免误触发点歌）。
type RecordHandler func(Record) (consumed bool)

// backoffCap 是连续失败退避的最大倍数（8x 间隔封顶，约 24s@3s）。
const backoffCap = 8

// backoffDelay 计算连续失败 fails 次后的退避时长：interval*2^fails，
// 封顶 8 倍间隔（防风控）。
func backoffDelay(fails int, interval time.Duration) time.Duration {
	d := interval
	for i := 0; i < fails && i < 3; i++ { // 2^3=8 即封顶，多了不乘
		d *= 2
	}
	if d > interval*backoffCap {
		d = interval * backoffCap
	}
	return d
}

// Poller 周期性拉取对话记录，把新指令分发给 Handler。
// 游标（lastQuery+时间戳）保证同一指令不重复触发；连续失败指数退避。
type Poller struct {
	parser   *Parser
	fetch    Fetcher
	interval time.Duration
	handler  Handler
	onRecord RecordHandler
	agent    AgentHook

	mu        sync.Mutex
	started   bool // loop 是否已启动（与 stopped 互斥保护，防 Start/Close 竞态双关 done）
	stopped   bool
	lastQuery string
	lastTime  int64
	fails     int

	stop      chan struct{}
	done      chan struct{}
	startOnce sync.Once
	closeOnce sync.Once
}

// PollerOption 定制 Poller（测试注入桩/小间隔）。
type PollerOption func(*Poller)

// WithFetcher 覆写拉取层。
func WithFetcher(f Fetcher) PollerOption { return func(p *Poller) { p.fetch = f } }

// WithParser 覆写指令解析器（共享已追加自定义规则的实例）。
func WithParser(pr *Parser) PollerOption { return func(p *Poller) { p.parser = pr } }

// WithRecordHandler 在每条新云端对话记录上调用；返回 true 会阻止该记录
// 继续作为常规音乐指令执行。处理函数必须快速返回，不能同步执行网络 I/O。
func WithRecordHandler(h RecordHandler) PollerOption {
	return func(p *Poller) { p.onRecord = h }
}

// WithAgentHook 注册未识别语音的回调：parser.Parse 未命中的新记录交给
// 它（已识别的音乐指令不会触发）。处理函数必须快速返回，不能同步执行
// 网络 I/O。
func WithAgentHook(h AgentHook) PollerOption {
	return func(p *Poller) { p.agent = h }
}

// WithInterval 覆写轮询间隔。
func WithInterval(d time.Duration) PollerOption { return func(p *Poller) { p.interval = d } }

// WithHandler 覆写指令回调。
func WithHandler(h Handler) PollerOption { return func(p *Poller) { p.handler = h } }

// NewPoller 构造轮询器（不启动）。默认间隔 3s（对齐
// config.VoicePollInterval），线上需注入 ConversationEndpoint。
// 未注入 Handler 时给 no-op 默认，避免 nil 回调 panic 崩掉进程。
func NewPoller(opts ...PollerOption) *Poller {
	p := &Poller{
		parser:   NewParser(),
		interval: 3 * time.Second,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	for _, o := range opts {
		o(p)
	}
	if p.handler == nil {
		p.handler = func(Command) {}
	}
	return p
}

// Start 启动轮询 goroutine；重复调用是 no-op。
// 已 Close 的轮询器不得复活（done 已关闭，重启会二次 close）。
func (p *Poller) Start() {
	p.startOnce.Do(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.stopped {
			return
		}
		p.started = true
		go p.loop()
	})
}

// Close 停止轮询并等待 goroutine 退出（不泄漏）；返回已关闭的 done。
// 未 Start 的轮询器也安全：直接关闭 done，不阻塞（回归修复：
// done 原本只在 loop 里 defer close，未启动就 Close 会永久阻塞）。
func (p *Poller) Close() <-chan struct{} {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		started := p.started
		if !p.stopped {
			close(p.stop)
			p.stopped = true
		}
		p.mu.Unlock()
		if !started {
			// 从未 Start：没有 loop 会关闭 done，这里代为关闭，避免 <-p.done 死锁
			close(p.done)
		}
	})
	<-p.done
	return p.done
}

// loop 是轮询主循环：每 interval 拉一次；失败退避，成功重置。
func (p *Poller) loop() {
	defer close(p.done)
	for {
		p.pollOnce()
		// 退避：连续失败时等待倍增（封顶），成功后回落到正常间隔。
		p.mu.Lock()
		fails := p.fails
		p.mu.Unlock()
		delay := p.interval
		if fails > 0 {
			delay = backoffDelay(fails, p.interval)
		}
		select {
		case <-p.stop:
			return
		case <-time.After(delay):
		}
	}
}

// pollOnce 执行一次拉取 + 游标比对 + 分发。记录按最新在前解析，
// 游标只前进：仅 time 更晚（或同秒不同 query）视为新指令。
func (p *Poller) pollOnce() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	records, err := p.fetch.Fetch(ctx)
	if err != nil {
		p.mu.Lock()
		p.fails++
		p.mu.Unlock()
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fails = 0

	// records 最新在前 → 倒序遍历（旧→新），旧指令先触发，游标终值落在最新。
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		if !p.isNewLocked(r) {
			continue
		}
		p.lastQuery, p.lastTime = r.Query, r.Time
		consumed := p.onRecord != nil && p.onRecord(r)
		if consumed {
			continue
		}
		if cmd, ok := p.parser.Parse(r.Query); ok {
			p.handler(cmd)
		} else if p.agent != nil {
			p.agent(r) // 未识别 → 转发 Agent 大脑（异步实现，快速返回）
		}
	}
}

// isNewLocked 判断记录是否晚于游标（调用方须持锁）。
func (p *Poller) isNewLocked(r Record) bool {
	if r.Time > p.lastTime {
		return true
	}
	// 同秒多条：不同 query 视为新指令，完全相同视为重复。
	return r.Time == p.lastTime && r.Query != p.lastQuery && p.lastQuery != ""
}
