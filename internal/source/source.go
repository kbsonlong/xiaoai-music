// Package source 定义在线音乐源的统一接口与失败缓存。
//
// Track 类型放在 internal/model（而不是这里），因为本地库
// (internal/library) 和在线源 (internal/source/netease) 都要用它，
// 独立小包可避免两个包互相依赖。
package source

import (
	"context"
	"sync"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/model"
)

// Source 是一个在线音乐源（如 netease）必须实现的能力。
type Source interface {
	// Search 按关键词搜索，返回候选曲目（Track.Source 应标明来源）。
	Search(ctx context.Context, query string) ([]model.Track, error)
	// StreamURL 解析出可直接播放的 URL；不可播（无版权/VIP/试听）
	// 应返回错误，由调用方记入 FailCache。
	StreamURL(ctx context.Context, track model.Track) (string, error)
}

// failTTL 是失败记录的有效期：12 小时内不再对该歌发起网络请求。
const failTTL = 12 * time.Hour

// FailCache 记录"取链失败"的歌曲 ID → 失败时间，
// 任何网络尝试之前先查它，避免对已知不可播的歌反复打接口。
// 线程安全；过期条目在查询时惰性清理。
type FailCache struct {
	mu   sync.Mutex
	fail map[string]time.Time
	now  func() time.Time // 可注入时钟，便于测试
}

// NewFailCache 构造 FailCache；now 一般传 time.Now，
// 测试可注入假时钟。
func NewFailCache(now func() time.Time) *FailCache {
	return &FailCache{
		fail: make(map[string]time.Time),
		now:  now,
	}
}

// Mark 记录一次失败（重复标记会刷新失败时间）。
func (fc *FailCache) Mark(songID string) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.fail[songID] = fc.now()
}

// Blocked 报告该歌是否在失败缓存的有效期内。
// 顺带清理过期条目。
func (fc *FailCache) Blocked(songID string) bool {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	t, ok := fc.fail[songID]
	if !ok {
		return false
	}
	if fc.now().Sub(t) >= failTTL {
		delete(fc.fail, songID)
		return false
	}
	return true
}
