// Package library 管理本地音乐库：启动时递归扫描 MusicDir，
// 支持重扫（Rescan）、线程安全访问与按标题/歌手的模糊搜索。
package library

import (
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/kbsonlong/xiaoai-music/internal/model"
)

// audioExts 是允许入库的音频扩展名（小写、不含点）。
var audioExts = map[string]bool{
	"mp3":  true,
	"flac": true,
	"m4a":  true,
	"wav":  true,
	"aac":  true,
}

// Library 是本地音乐库：启动扫描一次，后续 Rescan 增量刷新。
// 所有公开方法均加互斥锁，可被 HTTP handler 与轮询协程并发调用。
type Library struct {
	mu     sync.RWMutex
	dir    string
	tracks []model.Track
}

// New 创建 Library 并完成一次全量扫描。
func New(dir string) (*Library, error) {
	lib := &Library{dir: dir}
	if err := lib.Rescan(); err != nil {
		return nil, err
	}
	return lib, nil
}

// Dir 返回库根目录。
func (l *Library) Dir() string { return l.dir }

// Rescan 重新扫描整棵目录树，替换内存中的曲目列表。
func (l *Library) Rescan() error {
	var tracks []model.Track
	err := filepath.WalkDir(l.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// 根目录不存在等错误要向上抛；子目录权限问题则跳过。
			if path == l.dir {
				return err
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
		if !audioExts[ext] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil // 文件可能刚被删除，跳过
		}
		tracks = append(tracks, buildTrack(path, ext, info.Size()))
		return nil
	})
	if err != nil {
		return fmt.Errorf("扫描音乐目录 %s: %w", l.dir, err)
	}
	sort.Slice(tracks, func(i, j int) bool { return tracks[i].Path < tracks[j].Path })

	l.mu.Lock()
	l.tracks = tracks
	l.mu.Unlock()
	return nil
}

// Tracks 返回当前曲目列表的快照（拷贝，避免外部改动内部状态）。
func (l *Library) Tracks() []model.Track {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]model.Track, len(l.tracks))
	copy(out, l.tracks)
	return out
}

// Search 按标题或歌手做大小写不敏感的子串模糊匹配；
// 空查询返回全部曲目。
func (l *Library) Search(query string) []model.Track {
	tracks := l.Tracks()
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return tracks
	}
	var out []model.Track
	for _, t := range tracks {
		if strings.Contains(strings.ToLower(t.Title), q) ||
			strings.Contains(strings.ToLower(t.Artist), q) {
			out = append(out, t)
		}
	}
	return out
}

// buildTrack 由文件路径构造 Track，优先从 ID3/FLAC 标签取标题与歌手。
func buildTrack(path, ext string, size int64) model.Track {
	title, artist := id3Lite(path, ext)
	return model.Track{
		ID:             trackID(path),
		Title:          title,
		Artist:         artist,
		Path:           path,
		Ext:            ext,
		SizeBytes:      size,
		NeedsTranscode: ext == "flac" || ext == "wav",
		Source:         "local",
	}
}

// trackID 由路径哈希生成稳定 ID（同一路径恒定，重扫不变）。
func trackID(path string) string {
	h := sha1.Sum([]byte(path))
	return fmt.Sprintf("local-%d", binary.BigEndian.Uint64(h[:8]))
}

// id3Lite 尽力读取标题/歌手标签：mp3 走 ID3v2，flac 走 Vorbis Comment，
// 失败或无标签则退回文件名（歌手留空）。
func id3Lite(path, ext string) (title, artist string) {
	switch ext {
	case "mp3", "aac":
		t, a := id3v2Title(path)
		if t != "" || a != "" {
			// 标签里有内容就用标签；缺标题时补上文件名。
			if t == "" {
				t = title
			}
			return t, a
		}
	case "flac":
		t, a := flacTitle(path)
		if t != "" || a != "" {
			if t == "" {
				t = title
			}
			return t, a
		}
	case "m4a", "wav":
		// v1 不解析 M4A/WAV 元数据，直接用文件名。
	}
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base)), ""
}
