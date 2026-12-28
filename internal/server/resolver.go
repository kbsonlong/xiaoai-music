// Package server 组装播放服务对外的两个入口：
//
//   - Resolver：把自然语言 query 解析成可播的 arbiter.Item
//     （本地曲库优先，无命中走在线源，FailCache 跳已知废歌）；
//   - Controller：指令执行引擎（语音与 HTTP API 共用），把 play/pause/
//     resume/skip/音量 指令串行分发到 arbiter；
//   - Server：REST 端点（Task 16）。
//
// 本包不直接触网（在线源经 source.Source 注入），音箱 I/O 全部收敛到
// arbiter 的唯一 goroutine。
package server

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	"github.com/kbsonlong/xiaoai-music/internal/arbiter"
	"github.com/kbsonlong/xiaoai-music/internal/library"
	"github.com/kbsonlong/xiaoai-music/internal/model"
	"github.com/kbsonlong/xiaoai-music/internal/source"
)

// maxOnlineCandidates 单次解析最多尝试的在线候选数：逐个取链失败就换
// 下一首，防止对整个搜索结果刷取链接口（风控）。
const maxOnlineCandidates = 3

// ErrNoPlayableSource 表示本地无命中且在线源没有可播的歌。
// HTTP 层映射为 404，语音路径只记日志（v1 无 TTS 反馈）。
var ErrNoPlayableSource = errors.New("server: 未找到可播放源")

// Resolver 把 query 解析为 arbiter.Item。
//
// 解析顺序（Task 15 语义）：
//  1. 本地曲库优先：library.Search 命中即用，多条命中时优先挑
//     NeedsTranscode=false 的（可直接推流，无需转码）；
//  2. 本地无命中走在线源：先按 FailCache 过滤已知废歌，再逐候选
//     StreamURL，失败 Mark 后换下一首。
type Resolver struct {
	lib        *library.Library
	online     source.Source
	fails      *source.FailCache
	publicBase string // 音箱可达的本服务基地址，如 http://192.168.3.18:58093
}

// NewResolver 构造解析器。online/fails 允许 nil（仅本地曲库场景），
// nil 时直接跳过在线路径。
func NewResolver(lib *library.Library, online source.Source, fails *source.FailCache, publicBase string) *Resolver {
	return &Resolver{lib: lib, online: online, fails: fails, publicBase: publicBase}
}

// Resolve 解析 query 为可播 Item。找不到可播源返回 ErrNoPlayableSource
// （在线接口故障等其他错误按原样上抛）。
func (r *Resolver) Resolve(ctx context.Context, query string) (arbiter.Item, error) {
	if it, ok := r.resolveLocal(query); ok {
		return it, nil
	}
	return r.resolveOnline(ctx, query)
}

// Search 为 Web UI 返回候选：本地命中在前，在线候选在后。
// 只列表不取链、不写 FailCache（点播时才走 Resolve 解析）；
// 在线搜索失败静默降级（UI 仍展示本地结果）。
func (r *Resolver) Search(ctx context.Context, q string) []model.Track {
	var out []model.Track
	out = append(out, r.lib.Search(q)...)
	if r.online != nil {
		if ts, err := r.online.Search(ctx, q); err == nil {
			out = append(out, ts...)
		}
	}
	return out
}

// ResolveByID 按 trackID 精确解析本地曲库曲目（HTTP trackId 点播路径）。
// 只扫本地不触网；未命中返回 ErrNoPlayableSource（HTTP 映射 404）。
func (r *Resolver) ResolveByID(id string) (arbiter.Item, error) {
	for _, t := range r.lib.Tracks() {
		if t.ID == id {
			name := filepath.Base(t.Path)
			return arbiter.Item{
				Track: t,
				URL:   r.publicBase + "/audio/" + url.PathEscape(name),
			}, nil
		}
	}
	return arbiter.Item{}, ErrNoPlayableSource
}

// resolveLocal 本地优先：命中返回 true。本地 URL = PublicBase + /audio/
// + PathEscape(文件名)——音箱经 HTTP Range 拉流，文件名可能含空格/中文，
// 必须转义（AudioHandler 收到的是解码后的纯文件名，正好还原）。
func (r *Resolver) resolveLocal(query string) (arbiter.Item, bool) {
	hits := r.lib.Search(query)
	if len(hits) == 0 {
		return arbiter.Item{}, false
	}
	pick := hits[0]
	for _, t := range hits {
		if !t.NeedsTranscode {
			pick = t
			break
		}
	}
	name := filepath.Base(pick.Path)
	return arbiter.Item{
		Track: pick,
		URL:   r.publicBase + "/audio/" + url.PathEscape(name),
	}, true
}

// resolveOnline 在线兜底：搜索 → 过滤废歌 → 逐候选取链（失败 Mark）。
func (r *Resolver) resolveOnline(ctx context.Context, query string) (arbiter.Item, error) {
	if r.online == nil {
		return arbiter.Item{}, ErrNoPlayableSource
	}
	tracks, err := r.online.Search(ctx, query)
	if err != nil {
		return arbiter.Item{}, fmt.Errorf("在线搜索 %q: %w", query, err)
	}
	tried := 0
	var lastErr error
	for _, t := range tracks {
		if tried >= maxOnlineCandidates {
			break
		}
		// 已知废歌（12h 内取链失败过）直接跳过，不发网络请求。
		if r.fails != nil && r.fails.Blocked(t.ID) {
			continue
		}
		tried++
		u, err := r.online.StreamURL(ctx, t)
		if err != nil {
			// 记入失败缓存并换下一候选；无版权/VIP 歌不再反复试。
			if r.fails != nil {
				r.fails.Mark(t.ID)
			}
			lastErr = err
			continue
		}
		return arbiter.Item{Track: t, URL: u}, nil
	}
	if lastErr != nil {
		return arbiter.Item{}, fmt.Errorf("%w（最近失败: %v）", ErrNoPlayableSource, lastErr)
	}
	return arbiter.Item{}, ErrNoPlayableSource
}
