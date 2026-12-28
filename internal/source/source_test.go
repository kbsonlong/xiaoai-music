package source

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/model"
)

// fakeClock 是可注入的假时钟，测试里手动推进时间。
type fakeClock struct{ now time.Time }

func (f *fakeClock) Now() time.Time { return f.now }
func (f *fakeClock) Advance(d time.Duration) {
	f.now = f.now.Add(d)
}

func TestFailCacheMarkAndBlocked(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)}
	fc := NewFailCache(clk.Now)

	fc.Mark("186016")
	if !fc.Blocked("186016") {
		t.Error("刚标记的歌应被拦截")
	}
	if fc.Blocked("other") {
		t.Error("未标记的歌不应被拦截")
	}

	// 推进 11h59m：仍在 12h 有效期内
	clk.Advance(12*time.Hour - time.Minute)
	if !fc.Blocked("186016") {
		t.Error("12h 内应仍被拦截")
	}
	// 推进到 12h+1s：过期，应放行
	clk.Advance(time.Minute + time.Second)
	if fc.Blocked("186016") {
		t.Error("超过 12h 应过期放行")
	}
}

func TestFailCacheReblockAfterExpiry(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)}
	fc := NewFailCache(clk.Now)

	fc.Mark("a")
	clk.Advance(13 * time.Hour) // 过期
	fc.Mark("a")                // 重新标记，时间应刷新
	clk.Advance(11 * time.Hour)
	if !fc.Blocked("a") {
		t.Error("重新标记后 12h 内应被拦截")
	}
}

func TestFailCacheConcurrent(t *testing.T) {
	clk := &fakeClock{now: time.Now()}
	fc := NewFailCache(clk.Now)
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func(n int) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 100; j++ {
				id := string(rune('a' + n%26))
				fc.Mark(id)
				_ = fc.Blocked(id)
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}

// failingSource 搜索成功但取链恒失败，用于验证组合逻辑（如有的话）。
type failingSource struct{}

func (failingSource) Search(_ context.Context, q string) ([]model.Track, error) {
	return []model.Track{{ID: "42", Title: q, Source: "netease"}}, nil
}

func (failingSource) StreamURL(_ context.Context, _ model.Track) (string, error) {
	return "", errors.New("无版权")
}

func TestSourceInterface(t *testing.T) {
	var s Source = failingSource{}
	tracks, err := s.Search(context.Background(), "晴天")
	if err != nil || len(tracks) != 1 {
		t.Fatalf("Search 失败: %v %v", tracks, err)
	}
	if _, err := s.StreamURL(context.Background(), tracks[0]); err == nil {
		t.Error("failingSource.StreamURL 应返回错误")
	}
}
