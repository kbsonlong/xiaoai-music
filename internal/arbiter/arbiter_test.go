package arbiter

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/mina"
	"github.com/kbsonlong/xiaoai-music/internal/model"
)

// stubSpeaker 是 Speaker 的假实现：记录全部操作序列，测试按需查询/修改
// 播放状态，不发起任何网络请求。
type stubSpeaker struct {
	mu      sync.Mutex
	ops     []string // 按时间顺序记录："volume:<n>" / "play:<url>" / "stop"
	st      mina.PlayStatus
	playErr error
}

func (s *stubSpeaker) PlayURL(streamURL string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, "play:"+streamURL)
	return s.playErr
}

func (s *stubSpeaker) Status() (*mina.PlayStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	return &st, nil
}

func (s *stubSpeaker) SetVolume(v int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, fmt.Sprintf("volume:%d", v))
	return nil
}

func (s *stubSpeaker) Pause() error { return nil }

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

// 空闲时 Skip：无当前曲则只跳到队首，不调用 Stop。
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

	a.Enqueue(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	a.Skip()
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "Skip 应从队列补播")
	if n := sp.countOp("stop"); n != 0 {
		t.Fatalf("空闲 Skip 不应 Stop，实际 %d 次", n)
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

// 推流失败：当前曲标记为未在播，下一轮询周期自动跳到队列下一首（不无限重试）。
func TestPlayErrorAdvances(t *testing.T) {
	sp := &stubSpeaker{playErr: fmt.Errorf("推流失败")}
	a := New(sp, 30, 20*time.Millisecond)
	a.Start()
	defer a.Close()

	a.Enqueue(Item{Track: track("t1"), URL: "http://x/1.mp3"})
	a.Enqueue(Item{Track: track("t2"), URL: "http://x/2.mp3"})
	// t1 推流失败（失败后 playErr 清除，stub 允许 t2 成功）
	waitFor(t, func() bool { return sp.countOp("play:") == 1 }, "t1 应尝试推流")
	sp.mu.Lock()
	sp.playErr = nil
	sp.mu.Unlock()
	waitFor(t, func() bool { return sp.countOp("play:") == 2 }, "t2 应在下一周期续播")
	snap := a.Snapshot()
	if snap.Current == nil || snap.Current.Track.ID != "t2" {
		t.Fatalf("当前曲应为 t2，实际 %+v", snap.Current)
	}
}
