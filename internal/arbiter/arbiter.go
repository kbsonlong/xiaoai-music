// Package arbiter 是音箱播放的唯一仲裁者：单 goroutine 持有音箱控制权，
// 对外提供入队/立即播放/跳过/停止四类指令，并在后台按 StatusPollInterval
// 轮询 play_status 实现曲终自动续播（queue advance）。
//
// 仲裁规则 v1：
//   - 队列 FIFO；Enqueue = 追加（空闲时立即开播，播放中不打断）；
//   - PlayNow = 清队列直接播（打断当前曲：先 Stop 再推新流）；
//   - 每 pollInterval 轮询 play_status：状态 ≠ playing 且队列非空 → 播下一首；
//     队列空 → 不管（自然结束，不循环占音箱）；
//   - Skip = 停当前 + 播下一首；Stop = 停当前 + 清队列。
//
// 本包不 import mina 的任何行为逻辑——Speaker 接口由调用方注入
// （*mina.Engine 结构上天然满足，测试注入 stub）。唯一例外是 Status 的
// 返回类型必须与 mina.PlayStatus 完全一致才能结构化匹配，因此用类型别名
// 引用之（纯类型依赖，不调用任何 mina 函数）。
package arbiter

import (
	"sync"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/mina"
	"github.com/kbsonlong/xiaoai-music/internal/model"
)

// PlayStatus 与 mina.PlayStatus 是同一类型（别名），仅为了让 Speaker
// 接口签名与 *mina.Engine 的方法集逐字匹配。
type PlayStatus = mina.PlayStatus

// Speaker 是 arbiter 对音箱控制权的最小接口。*mina.Engine 天然满足；
// 测试注入假实现。
//
// 实现契约：所有方法必须自带超时/非阻塞（底层 ubus/HTTP 调用须设截止
// 时间）。arbiter 以单 goroutine 串行执行全部 Speaker I/O，任何一个
// 方法无限期阻塞都会停摆仲裁器——轮询、指令全部失效，且 Close 会
// 永久挂起在退出等待上。
type Speaker interface {
	PlayURL(streamURL string) error
	Status() (*PlayStatus, error)
	SetVolume(volume int) error
	Pause() error
	Stop() error
}

// Item 是队列元素：已解析好的流 URL 由调用方填好（Resolve 是调用方的职责）。
type Item struct {
	Track model.Track
	URL   string
}

// Snapshot 是当前播放状态的只读快照，供 Web API（GET /api/status）使用。
type Snapshot struct {
	// Current 是当前曲（空闲时为 nil）。
	Current *Item
	// Queue 是排队中的曲目副本（FIFO，队首为下一首）。
	Queue []Item
	// Playing 表示我们推的流正在音箱上播放。
	Playing bool
	// Paused 表示当前曲被 Pause 暂停（与 Playing 互斥）。
	Paused bool
	// Volume 是本进程最近一次设置的统一音量（0-100）。
	Volume int
	// LastErr 是最近一次推流（startItem）失败的原因：推流成功后清空，
	// 供外部观测「为什么没声音」。无失败记录时为 nil。
	LastErr error
}

const defaultPollInterval = 10 * time.Second

// Arbiter 单 goroutine 串行化所有音箱 I/O；指令方法只改状态并发信号，
// 真正的 Stop/PlayURL 全部在轮询 goroutine 内执行，天然防重入。
type Arbiter struct {
	sp       Speaker
	volume   int           // <0 = 不设音量；否则每次推流前与启动时 SetVolume
	interval time.Duration // play_status 轮询周期

	mu        sync.Mutex
	queue     []Item
	current   *Item
	playing   bool      // 当前曲是否已成功推流（乐观标记，轮询确认）
	lastStart time.Time // 最近一次推流时间；一个周期内视作宽限期

	pendingPlay *Item // PlayNow 待执行
	pendingSkip bool  // Skip 待执行
	pendingStop bool  // Stop 待执行
	pendingAuto bool  // Enqueue 空闲补播待执行（与显式指令同轮消化，避免竞态）
	lastErr     error // 最近一次推流失败原因；成功推流后清空（可观测性）

	pendingPause  bool // Pause 待执行
	pendingResume bool // Resume 待执行
	pendingVol    *int // SetVolume 待执行（非 nil 时应用）
	paused        bool // 暂停中：轮询不得曲终续播/清当前曲

	notify    chan struct{} // 指令到来信号（缓冲 1，合并连发）
	stopCh    chan struct{} // Close 信号
	done      chan struct{} // 轮询 goroutine 退出
	started   bool
	startOnce sync.Once
	closeOnce sync.Once
}

// New 创建仲裁器。volume 语义对齐 config.Volume（0-100 均为合法音量，
// 0 = 静音而非禁用）；传负数可整体禁用自动设音量。pollInterval <= 0 时
// 取默认 10s。
func New(sp Speaker, volume int, pollInterval time.Duration) *Arbiter {
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	return &Arbiter{
		sp:       sp,
		volume:   volume,
		interval: pollInterval,
		notify:   make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// Start 启动轮询 goroutine（幂等）。
func (a *Arbiter) Start() {
	a.startOnce.Do(func() {
		a.mu.Lock()
		a.started = true
		a.mu.Unlock()
		go a.loop()
	})
}

// Close 停止轮询并等待 goroutine 退出（不泄漏）；未 Start 时安全返回。
func (a *Arbiter) Close() {
	a.closeOnce.Do(func() { close(a.stopCh) })
	a.mu.Lock()
	st := a.started
	a.mu.Unlock()
	if st {
		<-a.done
	}
}

// Enqueue 追加到队尾（FIFO）。空闲时立即开播；播放中不打断当前曲，
// 等它自然结束后续播。
func (a *Arbiter) Enqueue(it Item) {
	a.mu.Lock()
	a.queue = append(a.queue, it)
	if a.current == nil && !a.playing {
		a.pendingAuto = true // 空闲入队：标记立即补播
	}
	a.mu.Unlock()
	a.nudge()
}

// PlayNow 清空队列并立即播放 it；若当前有曲在播，先 Stop 再推新流（打断）。
func (a *Arbiter) PlayNow(it Item) {
	a.mu.Lock()
	a.pendingPlay = &it
	a.mu.Unlock()
	a.nudge()
}

// Skip 停当前曲并播下一首；队列空则只停不播。
func (a *Arbiter) Skip() {
	a.mu.Lock()
	a.pendingSkip = true
	a.mu.Unlock()
	a.nudge()
}

// Stop 停当前曲并清空队列，回到空闲。
func (a *Arbiter) Stop() {
	a.mu.Lock()
	a.pendingStop = true
	a.mu.Unlock()
	a.nudge()
}

// Pause 暂停当前曲：保留队列与当前曲指针，Resume 可继续。
// 空闲时是 no-op（只落暂停标记，不影响后续指令）。
func (a *Arbiter) Pause() {
	a.mu.Lock()
	a.pendingPause = true
	a.mu.Unlock()
	a.nudge()
}

// Resume 恢复播放。v1 最小实现：重推当前曲的流（从头播放）；
// ubus 无「从暂停位置续播」接口，位置续播留给 v2。无当前曲时是 no-op。
func (a *Arbiter) Resume() {
	a.mu.Lock()
	a.pendingResume = true
	a.mu.Unlock()
	a.nudge()
}

// SetVolume 运行期调整统一音量（0-100 夹紧）：立即作用于音箱，并且
// 后续每次推流沿用新值（startItem 以 a.volume 为准）。负值语义对齐 New：
// ≤-100 的入参经夹紧后落 0，因此这里不允许负值——disable 语义只在
// 构造期有效。为何不直连 Speaker：音箱控制权归轮询 goroutine 独占，
// 从外部并发调用会破坏「唯一写者」纪律。
func (a *Arbiter) SetVolume(v int) {
	if v < 0 {
		v = 0
	} else if v > 100 {
		v = 100
	}
	a.mu.Lock()
	a.pendingVol = &v
	a.mu.Unlock()
	a.nudge()
}

// Snapshot 返回当前曲 + 队列 + playing + 最近推流错误的只读快照。
// Volume 是本进程最近一次设置的统一音量（未设过 = New 传入值），
// 不是音箱侧实时值；Paused 表示当前曲处于暂停。
func (a *Arbiter) Snapshot() Snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := Snapshot{Playing: a.playing, LastErr: a.lastErr, Volume: a.volume, Paused: a.paused}
	if a.current != nil {
		c := *a.current
		s.Current = &c
	}
	s.Queue = append([]Item(nil), a.queue...)
	return s
}

// nudge 唤醒轮询 goroutine 处理新指令（非阻塞，连发合并为一次）。
func (a *Arbiter) nudge() {
	select {
	case a.notify <- struct{}{}:
	default:
	}
}

// loop 是持有音箱控制权的唯一 goroutine。
func (a *Arbiter) loop() {
	defer close(a.done)
	// 启动即统一音量（XM_VOLUME）；失败不致命，下次推流前还会再设。
	if a.volume >= 0 {
		_ = a.sp.SetVolume(a.volume)
	}
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	for {
		select {
		case <-a.stopCh:
			return
		case <-ticker.C:
			a.onTick()
		case <-a.notify:
			a.onCommand()
		}
	}
}

// onCommand 在 loop goroutine 内消化指令，优先级 Stop > PlayNow > Skip >
// 空闲补播。所有待执行意图在一把锁下一次性取出后串行执行，执行完再检查
// 是否有新积压（nudge 信号会被合并丢弃，靠重读兜底），杜绝 Enqueue+Skip
// 连发时「自动开播」与「跳过」分两轮执行导致的互相踩踏。所有 Speaker
// I/O 均在此 goroutine 内执行，串行化即防重入。
func (a *Arbiter) onCommand() {
	for {
		a.mu.Lock()
		stopReq := a.pendingStop
		playItem := a.pendingPlay
		skipReq := a.pendingSkip
		pauseReq := a.pendingPause
		resumeReq := a.pendingResume
		volReq := a.pendingVol
		autoReq := a.pendingAuto
		a.pendingStop = false
		a.pendingPlay = nil
		a.pendingSkip = false
		a.pendingAuto = false
		a.pendingPause = false
		a.pendingResume = false
		a.pendingVol = nil
		wasPlaying := a.playing
		a.mu.Unlock()

		switch {
		case stopReq: // 停当前 + 清队列
			if wasPlaying {
				a.sp.Stop()
			}
			a.mu.Lock()
			a.queue = nil
			a.current = nil
			a.playing = false
			a.paused = false // 打断性指令一律解除暂停态
			a.mu.Unlock()
		case playItem != nil: // 打断：先 Stop 再推新流，PlayNow 清队列
			if wasPlaying {
				a.sp.Stop()
			}
			a.mu.Lock()
			a.queue = nil
			a.paused = false
			a.mu.Unlock()
			a.startItem(*playItem)
		case skipReq: // 停当前 + 播下一首
			a.mu.Lock()
			wasPaused := a.paused
			a.paused = false
			var next *Item
			if len(a.queue) > 0 {
				it := a.queue[0]
				a.queue = a.queue[1:]
				next = &it
			}
			if next == nil {
				a.current = nil
				a.playing = false
			}
			a.mu.Unlock()
			// 暂停中跳过同样要停掉音箱里的挂起流（否则旧流一直悬在暂停态）。
			if wasPlaying || wasPaused {
				a.sp.Stop()
			}
			if next != nil {
				a.startItem(*next)
			}
		case pauseReq: // 暂停当前曲：保留队列与当前曲，轮询侧靠 paused 不抢
			a.mu.Lock()
			hasCur := a.current != nil
			a.paused = true
			a.playing = false
			a.mu.Unlock()
			if hasCur {
				a.sp.Pause()
			}
		case resumeReq: // 恢复：v1 重推当前曲（从头播）；无当前曲自然落空
			a.mu.Lock()
			cur := a.current
			a.paused = false
			a.mu.Unlock()
			if cur != nil {
				a.startItem(*cur)
			}
		case volReq != nil: // 运行期音量：立即生效，后续推流沿用
			a.mu.Lock()
			a.volume = *volReq
			a.mu.Unlock()
			a.sp.SetVolume(*volReq)
		case autoReq: // 空闲补播（Enqueue 唤醒路径）；已被其他指令抢先则自然落空
			a.mu.Lock()
			idle := a.current == nil && !a.playing && len(a.queue) > 0
			var next *Item
			if idle {
				it := a.queue[0]
				a.queue = a.queue[1:]
				next = &it
			}
			a.mu.Unlock()
			if next != nil {
				a.startItem(*next)
			}
		default:
			return // 无积压指令，回到事件循环
		}
	}
}

// startItem 设音量后推流（推流前 set_volume，音量统一）；仅在 loop
// goroutine 内调用。成功后乐观标记 playing，由下一次轮询确认。
func (a *Arbiter) startItem(it Item) error {
	if a.volume >= 0 {
		_ = a.sp.SetVolume(a.volume)
	}
	err := a.sp.PlayURL(it.URL)
	a.mu.Lock()
	a.current = &it
	a.playing = err == nil
	a.paused = false // 推流即覆盖暂停态
	if err != nil {
		a.lastErr = err // 失败留痕，供 Snapshot 观测；推流成功即清空
	} else {
		a.lastErr = nil
	}
	a.lastStart = time.Now()
	a.mu.Unlock()
	return err
}

// onTick 每 interval 轮询一次 play_status，实现曲终续播。
func (a *Arbiter) onTick() {
	a.mu.Lock()
	cur := a.current
	paused := a.paused
	sinceStart := time.Since(a.lastStart)
	a.mu.Unlock()
	// 空闲（无当前曲）：空队列不动作，不占音箱。
	// 暂停中：状态 ≠ playing 是预期行为，绝不能当「曲终」清当前曲/续播。
	if cur == nil || paused {
		return
	}
	// 刚推流不到一个周期：音箱状态可能滞后（缓冲中），宽限一轮。
	if sinceStart < a.interval {
		return
	}
	st, err := a.sp.Status()
	if err != nil {
		return // 查询失败：下个周期重试
	}
	if st.Playing {
		return // 在播（无论是否我们的流都不抢）：继续
	}
	// 状态 ≠ playing：队列非空 → 播下一首；队列空 → 自然结束，清空快照。
	a.mu.Lock()
	if len(a.queue) == 0 {
		a.current = nil
		a.playing = false
		a.mu.Unlock()
		return
	}
	it := a.queue[0]
	a.queue = a.queue[1:]
	a.mu.Unlock()
	a.startItem(it)
}
