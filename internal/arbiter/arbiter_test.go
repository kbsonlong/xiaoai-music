package arbiter

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/mina"
	"github.com/kbsonlong/xiaoai-music/internal/model"
)

// stubSpeaker 是 Speaker 的假实现：记录全部操作序列，测试按需查询/修改
// 播放状态，不发起任何网络请求。
type stubSpeaker struct {
	mu        sync.Mutex
	ops       []string // 按时间顺序记录："volume:<n>" / "play:<url>" / "stop"
	st        mina.PlayStatus
	playErr   error
	statusErr error         // Status() 注入失败，测轮询错误路径
	block     chan struct{} // 非 nil 时 Status() 阻塞直至关闭（钉住轮询时机）
	inStatus  int32         // 原子标记：Status() 正在阻塞中
}

func (s *stubSpeaker) PlayURL(streamURL string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, "play:"+streamURL)
	return s.playErr
}

func (s *stubSpeaker) Status() (*mina.PlayStatus, error) {
	s.mu.Lock()
	st, statusErr, block := s.st, s.statusErr, s.block
	s.mu.Unlock()
	if block != nil {
		atomic.AddInt32(&s.inStatus, 1)
		<-block
		atomic.AddInt32(&s.inStatus, -1)
	}
	if statusErr != nil {
		return nil, statusErr
	}
	return &st, nil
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

// --- 测试辅助 ---

func (s *stubSpeaker) setStatus(st mina.PlayStatus) {
	s.mu.Lock()
	s.st = st
	s.mu.Unlock()
}

func (s *stubSpeaker) getOps() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ops...)
}

func (s *stubSpeaker) countOp(prefix string) int {
	n := 0
	for _, op := range s.getOps() {
		if len(op) >= len(prefix) && op[:len(prefix)] == prefix {
			n++
		}
	}
	return n
}

func track(id string) model.Track {
	return model.Track{ID: id, Title: "song-" + id, Artist: "tester", Source: "local"}
}

// waitFor 轮询等待条件成立，超时则 t.Fatal。
func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", msg)
}

// --- 用例 ---

// 新点播（空闲时 Enqueue）→ 设音量后推流，顺序正确。
func TestEnqueueIdlePlaysWithVolume(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 42, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "应推流一次")

	ops := sp.getOps()
	if len(ops) < 2 || ops[len(ops)-2] != "volume:42" || ops[len(ops)-1] != "play:http://x/1.mp3" {
		t.Fatalf("推流前应先设音量，实际 ops=%v", ops)
	}
	a.mu.Lock()
	cur := a.current
	a.mu.Unlock()
	if cur == nil || cur.Track.ID != "t1" {
		t.Fatalf("当前曲应为 t1，实际 %+v", cur)
	}
}

// volume<0 = 不设音量。
func TestVolumeDisabled(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, -1, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "应推流一次")
	if n := sp.countOp("volume:"); n != 0 {
		t.Fatalf("禁用音量时不应调用 SetVolume，实际 %d 次", n)
	}
}

// 播放中 PlayNow = 先 Stop 打断当前曲 + 清队列 + 直接播新曲。
func TestPlayNowInterruptsCurrent(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")
	sp.setStatus(mina.PlayStatus{Status: 1, Playing: true, IsOurs: true, AudioID: mina.OurAudioID})

	a.Enqueue(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	a.PlayNow(Item{Track: track("t3"), URL: "http://x/3.mp3"})

	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "t3 应打断并播放")
	if n := sp.countOp("stop"); n == 0 {
		t.Fatal("PlayNow 打断当前曲前应先 Stop")
	}
	ops := sp.getOps()
	if ops[len(ops)-1] != "play:http://x/3.mp3" {
		t.Fatalf("最后应播 t3，实际 ops=%v", ops)
	}
	if sp.countOp("play:http://x/2.mp3") != 0 {
		t.Fatal("PlayNow 应清队列，t2 不应被播")
	}
	snap := a.Snapshot()
	if snap.Current == nil || snap.Current.Track.ID != "t3" {
		t.Fatalf("当前曲应为 t3，实际 %+v", snap.Current)
	}
	if len(snap.Queue) != 0 {
		t.Fatalf("队列应为空，实际 %v", snap.Queue)
	}
	if !snap.Playing {
		t.Fatal("快照应标记 playing")
	}
}

// 曲终（状态 ≠ playing）且队列非空 → 自动播下一首。
func TestTrackEndAdvancesQueue(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	a.Enqueue(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")

	// 模拟 t1 自然播完
	sp.setStatus(mina.PlayStatus{Status: 0, Playing: false, IsOurs: true, AudioID: mina.OurAudioID})
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "t2 应续播")
	if sp.countOp("stop") != 0 {
		t.Fatal("自然曲终不应 Stop")
	}
	snap := a.Snapshot()
	if snap.Current == nil || snap.Current.Track.ID != "t2" {
		t.Fatalf("当前曲应为 t2，实际 %+v", snap.Current)
	}
	if len(snap.Queue) != 0 {
		t.Fatalf("队列应为空，实际 %v", snap.Queue)
	}
}

// 曲终且队列空 → 不动作（自然结束，不循环占音箱），快照清空当前曲。
func TestTrackEndEmptyQueueNoAction(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")
	sp.setStatus(mina.PlayStatus{Status: 0, Playing: false})

	// 等若干轮询周期，确认没有任何新动作
	time.Sleep(120 * time.Millisecond)
	if n := sp.countOp("play:"); n != 1 {
		t.Fatalf("空队列不应再推流，实际 %d 次", n)
	}
	if n := sp.countOp("stop"); n != 0 {
		t.Fatalf("空队列自然结束不应 Stop，实际 %d 次", n)
	}
	snap := a.Snapshot()
	if snap.Current != nil || snap.Playing {
		t.Fatalf("曲终后应清空当前曲，实际 %+v playing=%v", snap.Current, snap.Playing)
	}
}

// Skip = 停当前 + 播下一首。
func TestSkipPlaysNext(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	a.Enqueue(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")
	sp.setStatus(mina.PlayStatus{Status: 1, Playing: true, IsOurs: true, AudioID: mina.OurAudioID})

	a.Skip()
	waitFor(t, func() bool { return sp.countOp("stop") == 1 }, "Skip 应停当前曲")
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "Skip 应播下一首")
	ops := sp.getOps()
	last := len(ops) - 1
	if ops[last] != "play:http://x/2.mp3" || ops[last-2] != "stop" {
		t.Fatalf("Skip 应先 Stop 再推流（中间隔一次设音量），实际 ops=%v", ops)
	}
	snap := a.Snapshot()
	if snap.Current == nil || snap.Current.Track.ID != "t2" {
		t.Fatalf("当前曲应为 t2，实际 %+v", snap.Current)
	}
}

// 空闲时 Skip：无当前曲则不动、不调用 Stop；随后入队的曲目照常补播，
// 不会被遗留的 Skip 打断。先 Skip 后 Enqueue：无论两指令同轮消化还是
// 拆轮处理，Skip 都在空闲态消化（队列空 → 只清状态），断言不受调度
// 时序影响（若先 Enqueue 后 Skip，自动补播可能抢先开播 t2，Skip 就会
// 合理地 Stop 它，产生时序竞态）。
func TestSkipIdleStartsNext(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")
	sp.setStatus(mina.PlayStatus{Status: 0, Playing: false})
	waitFor(t, func() bool {
		snap := a.Snapshot()
		return snap.Current == nil
	}, "曲终应清空当前曲")

	a.Skip()
	a.Enqueue(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "应从队列补播 t2")
	if n := sp.countOp("stop"); n != 0 {
		t.Fatalf("空闲 Skip 不应 Stop，实际 %d 次", n)
	}
	snap := a.Snapshot()
	if snap.Current == nil || snap.Current.Track.ID != "t2" || !snap.Playing {
		t.Fatalf("当前曲应为 t2 且在播，实际 %+v", snap)
	}
}

// Stop = 停当前 + 清队列，之后不再有推流。
func TestStopClearsQueue(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	a.Enqueue(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")
	sp.setStatus(mina.PlayStatus{Status: 1, Playing: true, IsOurs: true, AudioID: mina.OurAudioID})

	a.Stop()
	waitFor(t, func() bool { return sp.countOp("stop") == 1 }, "Stop 应停当前曲")
	time.Sleep(80 * time.Millisecond)
	if n := sp.countOp("play:"); n != 1 {
		t.Fatalf("Stop 后不应再推流，实际 %d 次", n)
	}
	snap := a.Snapshot()
	if snap.Current != nil || len(snap.Queue) != 0 || snap.Playing {
		t.Fatalf("Stop 后应清空状态，实际 %+v", snap)
	}
}

// Close 后轮询 goroutine 退出，不泄漏。
func TestCloseStopsLoop(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()

	// 未 Start 时 Close 也应安全返回
	a2 := New(sp, 30, 20*time.Millisecond)
	done2 := make(chan struct{})
	go func() { a2.Close(); close(done2) }()
	select {
	case <-done2:
	case <-time.After(time.Second):
		t.Fatal("未 Start 时 Close 应立即返回")
	}

	a.Close()
	select {
	case <-a.done:
	case <-time.After(time.Second):
		t.Fatal("Close 后轮询 goroutine 未退出")
	}
	// Close 后再入队不 panic、不推流
	a.Enqueue(Item{Track: track("t9"), URL: "http://x/9.mp3"})
	time.Sleep(40 * time.Millisecond)
	if n := sp.countOp("play:"); n != 0 {
		t.Fatalf("Close 后不应推流，实际 %d 次", n)
	}
}

// 推流失败：当前曲标记为未在播且 Snapshot 暴露 LastErr，下一轮询周期
// 自动跳到队列下一首（不无限重试）；下一首推流成功后 LastErr 清空、
// Playing=true（经乐观标记确认 t2 真正成功，而非仅数 play 调用次数）。
// 时序控制：入队后立刻把状态置为 playing，让轮询在 playErr 清除前
// 全部空转，杜绝周期性续播抢先消耗 t2 造成的竞态。
func TestPlayErrorAdvances(t *testing.T) {
	errBoom := fmt.Errorf("推流失败")
	sp := &stubSpeaker{playErr: errBoom}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	sp.setStatus(mina.PlayStatus{Status: 1, Playing: true, IsOurs: true, AudioID: mina.OurAudioID})
	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	a.Enqueue(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	// t1 推流失败：此间轮询因 playing=true 空转，不会消耗队列
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应尝试推流")
	waitFor(t, func() bool {
		snap := a.Snapshot()
		return snap.LastErr == errBoom && !snap.Playing
	}, "失败后 Snapshot 应暴露 LastErr 且 Playing=false")
	if snap := a.Snapshot(); snap.Current == nil || snap.Current.Track.ID != "t1" {
		t.Fatalf("失败后当前曲应仍为 t1，实际 %+v", snap.Current)
	}

	// 清除失败注入并模拟曲终：下一轮询周期自动跳到 t2（推流成功）
	sp.mu.Lock()
	sp.playErr = nil
	sp.mu.Unlock()
	sp.setStatus(mina.PlayStatus{Status: 0, Playing: false, IsOurs: true, AudioID: mina.OurAudioID})
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "t2 应在下一周期续播")
	waitFor(t, func() bool {
		snap := a.Snapshot()
		return snap.Playing && snap.LastErr == nil
	}, "t2 成功后应 Playing=true 且 LastErr 清空")
	if snap := a.Snapshot(); snap.Current == nil || snap.Current.Track.ID != "t2" {
		t.Fatalf("当前曲应为 t2，实际 %+v", snap.Current)
	}
}

// Status() 查询失败：当期静默跳过、状态保持不动，下个周期重试不卡死
// （恢复后正常曲终续播）。
func TestStatusErrorRetries(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	// 先置 playing 再入队：等待推流期间轮询空转，时序确定
	sp.setStatus(mina.PlayStatus{Status: 1, Playing: true, IsOurs: true, AudioID: mina.OurAudioID})
	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	a.Enqueue(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")

	// 注入查询失败：轮询静默跳过，不改状态、不动作
	sp.mu.Lock()
	sp.statusErr = fmt.Errorf("查询失败")
	sp.mu.Unlock()
	time.Sleep(60 * time.Millisecond) // 至少跨两个轮询周期
	if n := sp.countOp("play:"); n != 1 {
		t.Fatalf("查询失败期间不应动作，实际推流 %d 次", n)
	}
	if snap := a.Snapshot(); snap.Current == nil || snap.Current.Track.ID != "t1" || !snap.Playing {
		t.Fatalf("查询失败期间状态应保持，实际 %+v", snap)
	}

	// 恢复查询且曲终：下一周期应正常续播 t2
	sp.mu.Lock()
	sp.statusErr = nil
	sp.mu.Unlock()
	sp.setStatus(mina.PlayStatus{Status: 0, Playing: false, IsOurs: true, AudioID: mina.OurAudioID})
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "恢复后应续播 t2")
	if snap := a.Snapshot(); snap.Current == nil || snap.Current.Track.ID != "t2" {
		t.Fatalf("恢复后当前曲应为 t2，实际 %+v", snap.Current)
	}
}

// Stop 与 PlayNow 连发：优先级 Stop > PlayNow。同批消化时 Stop 胜出，
// 待执行的 PlayNow 被抑制；Stop 落定后再发的 PlayNow 正常生效。
// 用阻塞的 Status() 把轮询 goroutine 钉在 onTick 内再下发两条指令，
// 保证它们在同一轮 onCommand 消化（真正的「连发」），消除调度竞态。
func TestStopPlayNowPriority(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")
	sp.setStatus(mina.PlayStatus{Status: 1, Playing: true, IsOurs: true, AudioID: mina.OurAudioID})

	// 钉住轮询 goroutine：等下一轮 onTick 阻塞在 Status() 上
	sp.mu.Lock()
	sp.block = make(chan struct{})
	sp.mu.Unlock()
	waitFor(t, func() bool { return atomic.LoadInt32(&sp.inStatus) > 0 }, "轮询应阻塞在 Status()")

	// 连发 Stop + PlayNow：同轮消化，Stop 优先且抑制 PlayNow
	a.Stop()
	a.PlayNow(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	close(sp.block)
	waitFor(t, func() bool {
		snap := a.Snapshot()
		return snap.Current == nil && !snap.Playing && len(snap.Queue) == 0
	}, "Stop 应胜出并回到空闲")
	if n := sp.countOp("play:"); n != 1 {
		t.Fatalf("同批连发时 PlayNow 应被 Stop 抑制，t2 不应播出，实际 %d 次", n)
	}
	if n := sp.countOp("stop"); n != 1 {
		t.Fatalf("Stop 应恰好停掉当前曲一次，实际 %d 次", n)
	}

	// Stop 落定后再发 PlayNow：不受此前抑制影响，正常播新曲
	a.PlayNow(Item{Track: track("t3"), URL: "http://x/3.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "Stop 落定后 PlayNow 应正常播 t3")
	if snap := a.Snapshot(); snap.Current == nil || snap.Current.Track.ID != "t3" || !snap.Playing {
		t.Fatalf("最终应播 t3，实际 %+v", snap)
	}
}

// --- Pause / Resume / SetVolume（Task 15）---

// 暂停 → 轮询不把暂停态当曲终清当前曲；恢复 → 重推当前曲。
func TestPauseThenResume(t *testing.T) {
	sp := &stubSpeaker{}
	// 短轮询周期：验证暂停期间多个 tick 不会清掉当前曲。
	a := New(sp, -1, 15*time.Millisecond)
	a.Start()
	defer a.Close()

	a.PlayNow(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")

	a.Pause()
	waitFor(t, func() bool { return sp.countOp("pause") == 1 }, "应调用音箱 pause")
	waitFor(t, func() bool {
		snap := a.Snapshot()
		return snap.Paused && !snap.Playing
	}, "快照应为暂停态")

	// 暂停态下跑过多个轮询周期，当前曲必须仍在（不被当曲终清掉）。
	time.Sleep(60 * time.Millisecond)
	snap := a.Snapshot()
	if snap.Current == nil || snap.Current.Track.ID != "t1" {
		t.Fatalf("暂停期间当前曲不应被轮询清掉: %+v", snap)
	}

	a.Resume()
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "Resume 应重推当前曲")
	waitFor(t, func() bool {
		snap := a.Snapshot()
		return snap.Playing && !snap.Paused
	}, "恢复后应为播放态")
}

// 空闲时 Pause 是 no-op（不调用音箱），Resume 无当前曲也是 no-op。
func TestPauseResumeIdleNoop(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, -1, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Pause()
	a.Resume()
	time.Sleep(50 * time.Millisecond)
	if n := sp.countOp("pause"); n != 0 {
		t.Fatalf("空闲 Pause 不应触达音箱，实际 %d 次", n)
	}
	if n := sp.countOp("play:"); n != 0 {
		t.Fatalf("空闲 Resume 不应推流，实际 %d 次", n)
	}
}

// PlayNow 打断暂停态：暂停中点新歌应解除暂停并播出新曲。
func TestPlayNowClearsPaused(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, -1, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.PlayNow(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")
	a.Pause()
	waitFor(t, func() bool { return sp.countOp("pause") == 1 }, "应调用音箱 pause")

	a.PlayNow(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "t2 应打断播出")
	snap := a.Snapshot()
	if snap.Paused || !snap.Playing || snap.Current.Track.ID != "t2" {
		t.Fatalf("打断后应为播放 t2 且非暂停: %+v", snap)
	}
}

// SetVolume：立即作用于音箱 + 后续推流沿用新值 + 夹紧 0-100。
func TestSetVolumeRuntime(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, -1, 20*time.Millisecond) // 构造期禁音量
	a.Start()
	defer a.Close()

	a.SetVolume(150) // 越界夹紧到 100
	waitFor(t, func() bool { return sp.countOp("volume:100") == 1 }, "150 应夹紧为 100")

	a.SetVolume(-5)
	waitFor(t, func() bool { return sp.countOp("volume:0") == 1 }, "-5 应夹紧为 0")

	a.SetVolume(55)
	waitFor(t, func() bool { return sp.countOp("volume:55") == 1 }, "应立即设 55")

	a.PlayNow(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("volume:55") == 2 }, "推流前应沿用运行期音量 55")

	if v := a.Snapshot().Volume; v != 55 {
		t.Fatalf("快照 Volume 应为 55，实际 %d", v)
	}
}

// 暂停中 Skip：音箱里的挂起流也要停掉（回归：曾只判 wasPlaying 导致
// 暂停态跳过后旧流悬在音箱上）。
func TestSkipWhilePausedStopsSpeaker(t *testing.T) {
	sp := &stubSpeaker{}
	a := New(sp, -1, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.PlayNow(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应开始播放")
	a.Pause()
	waitFor(t, func() bool { return sp.countOp("pause") == 1 }, "应暂停")

	a.Skip()
	waitFor(t, func() bool { return sp.countOp("stop") == 1 }, "暂停中 Skip 应停音箱")
	waitFor(t, func() bool {
		snap := a.Snapshot()
		return snap.Current == nil && !snap.Playing && !snap.Paused
	}, "跳过后应回到空闲")
}
