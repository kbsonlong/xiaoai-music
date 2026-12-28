package server

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/arbiter"
	"github.com/kbsonlong/xiaoai-music/internal/voice"
)

// cmdQueueDepth 是异步指令队列深度；满时丢弃并记日志——音箱指令时效性
// 强，积压的旧指令播放出来反而是事故。
const cmdQueueDepth = 64

// volumeStep 是音量增减步长（「音量调大/调小」一次 ±10）。
const volumeStep = 10

// handleTimeout 是单条指令的执行上限：Resolver 走网络（搜索+取链），
// 超时防指令卡死 worker。
const handleTimeout = 30 * time.Second

// Controller 是指令执行引擎：语音轮询（Task 15）与 HTTP API（Task 16）
// 共用的唯一入口，把指令串行分发到 arbiter。
//
// 并发模型：poller 的 Handler 是同步回调，绝不能在里面做网络 I/O，
// 因此 Dispatch 只入队（立即返回），真正的 Resolve/推流由后台 worker
// 按 FIFO 串行消费——顺序性保证了「连续喊两首歌按先后播」。
// HTTP API 需要同步拿结果，走 Handle（自带超时），与 worker 天然并发
// 安全（arbiter 内部单 goroutine 串行化）。
type Controller struct {
	arb    *arbiter.Arbiter
	res    *Resolver
	log    *log.Logger
	stopCh chan struct{}
	ch     chan voice.Command
	done   chan struct{}

	mu      sync.Mutex // 保护 volume/started/stopped（HTTP 读取 + worker 写入）
	started bool       // Start 已执行（loop 在跑）
	stopped bool       // Close 已执行（幂等标记）
	volume  int        // 当前统一音量（0-100）
}

// NewController 构造控制器。initialVolume 对齐 cfg.Volume；调用方须
// Start() 后 Dispatch/Handle 才有 worker 消费（Handle 不依赖 worker，
// 可直接用）。
func NewController(arb *arbiter.Arbiter, res *Resolver, initialVolume int, logger *log.Logger) *Controller {
	if logger == nil {
		logger = log.Default()
	}
	v := initialVolume
	if v < 0 {
		v = 0 // 运行期音量没有「禁用」语义，负值视为静音前先夹到 0
	}
	if v > 100 {
		v = 100
	}
	return &Controller{
		arb:    arb,
		res:    res,
		log:    logger,
		stopCh: make(chan struct{}),
		ch:     make(chan voice.Command, cmdQueueDepth),
		done:   make(chan struct{}),
		volume: v,
	}
}

// Start 启动指令 worker（幂等；Close 后不可复活）。
func (c *Controller) Start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started || c.stopped {
		return
	}
	c.started = true
	go c.loop()
}

// Close 停止 worker 并等待退出（幂等、并发安全）。未 Start 时 loop 不会
// 运行、done 无人关闭，必须在这里直接 close(done)，否则永久阻塞
// （与 voice poller 的 Close-before-Start 同款问题，2026-12-28 修复）。
func (c *Controller) Close() {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		<-c.done // 已 Close 过：等既有收尾完成（幂等收敛）
		return
	}
	c.stopped = true
	if !c.started {
		c.mu.Unlock()
		close(c.done)
		return
	}
	c.mu.Unlock()
	close(c.stopCh)
	<-c.done
}

// Dispatch 是 voice.Poller 的 Handler：只入队立即返回，绝不在回调里
// 做网络 I/O（轮询 goroutine 被阻塞会拖垮整个对话拉取节奏）。
func (c *Controller) Dispatch(cmd voice.Command) {
	select {
	case c.ch <- cmd:
	default:
		c.log.Printf("voice: 指令队列已满（%d），丢弃 %s %q", cmdQueueDepth, cmd.Action, cmd.Arg)
	}
}

// Handle 同步执行一条指令并返回结果（HTTP API 用；worker 内部同款）。
func (c *Controller) Handle(ctx context.Context, cmd voice.Command) error {
	switch cmd.Action {
	case voice.ActionPlay:
		// 语音语义 = 打断替换（now=true）；HTTP 侧经 Play 控制。
		return c.Play(ctx, cmd.Arg, true)
	case voice.ActionPause:
		c.arb.Pause()
	case voice.ActionResume:
		c.arb.Resume()
	case voice.ActionSkip:
		c.arb.Skip()
	case voice.ActionVolumeUp:
		return c.AddVolume(volumeStep)
	case voice.ActionVolumeDown:
		return c.AddVolume(-volumeStep)
	case voice.ActionVolumeSet:
		// Parse 已夹紧 0-100，这里防御性再夹一次（直连调用方可能绕过 Parse）。
		n, err := strconv.Atoi(cmd.Arg)
		if err != nil {
			return fmt.Errorf("音量值 %q 不是数字: %w", cmd.Arg, err)
		}
		return c.SetVolume(n)
	default:
		return fmt.Errorf("未知指令动作 %q", cmd.Action)
	}
	return nil
}

// Play 解析 query 并交给 arbiter：now=true 打断替换（PlayNow），
// false 追加队列（Enqueue）。找不到可播源返回 ErrNoPlayableSource。
func (c *Controller) Play(ctx context.Context, query string, now bool) error {
	it, err := c.res.Resolve(ctx, query)
	if err != nil {
		return err
	}
	if now {
		c.arb.PlayNow(it)
	} else {
		c.arb.Enqueue(it)
	}
	return nil
}

// PlayTrackID 按 trackID 点播本地曲库曲目（HTTP/Web UI 用）。
// trackId 只走本地精确匹配，不触发在线搜索。
func (c *Controller) PlayTrackID(_ context.Context, id string, now bool) error {
	it, err := c.res.ResolveByID(id)
	if err != nil {
		return err
	}
	if now {
		c.arb.PlayNow(it)
	} else {
		c.arb.Enqueue(it)
	}
	return nil
}

// SetVolume 设定统一音量（夹紧 0-100）：立即作用于音箱，后续推流沿用。
func (c *Controller) SetVolume(v int) error {
	if v < 0 {
		v = 0
	} else if v > 100 {
		v = 100
	}
	c.mu.Lock()
	c.volume = v
	c.mu.Unlock()
	c.arb.SetVolume(v)
	return nil
}

// AddVolume 在当前音量上增减 delta（夹紧 0-100）。读改写同一把锁内完成，
// 避免并发「音量调大」丢失更新。
func (c *Controller) AddVolume(delta int) error {
	c.mu.Lock()
	v := c.volume + delta
	if v < 0 {
		v = 0
	} else if v > 100 {
		v = 100
	}
	c.volume = v
	c.mu.Unlock()
	c.arb.SetVolume(v)
	return nil
}

// Volume 返回当前统一音量（进程视角；音箱侧实时值不做查询）。
func (c *Controller) Volume() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.volume
}

// loop 是指令 worker：FIFO 串行消费，逐条执行并记日志。
func (c *Controller) loop() {
	defer close(c.done)
	for {
		select {
		case cmd := <-c.ch:
			ctx, cancel := context.WithTimeout(context.Background(), handleTimeout)
			if err := c.Handle(ctx, cmd); err != nil {
				c.log.Printf("voice: 执行 %s %q 失败: %v", cmd.Action, cmd.Arg, err)
			}
			cancel()
		case <-c.stopCh:
			return
		}
	}
}
