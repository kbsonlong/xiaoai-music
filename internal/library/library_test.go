package library

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kbsonlong/xiaoai-music/internal/model"
)

// writeFiles 在临时目录里造一批测试音频文件。
func writeFiles(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for rel, data := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScanBasic(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string][]byte{
		"晴天.mp3":            {1, 2, 3},
		"Flower Dance.flac": {4, 5},
		"song.m4a":          {6},
		"note.wav":          {7},
		"clip.aac":          {8},
		"readme.txt":        []byte("skip me"),
		"nested/夜曲.mp3":     {9},
	})

	lib, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	tracks := lib.Tracks()
	if len(tracks) != 6 {
		t.Fatalf("期望 6 首曲目, 得到 %d: %+v", len(tracks), tracks)
	}
	byName := map[string]model.Track{}
	for _, tr := range tracks {
		byName[tr.Title] = tr
	}
	qt := byName["晴天"]
	if qt.Ext != "mp3" || qt.SizeBytes != 3 || qt.NeedsTranscode || qt.Source != "local" {
		t.Errorf("晴天.mp3 字段错误: %+v", qt)
	}
	if qt.ID == "" {
		t.Errorf("本地曲目应有稳定 ID")
	}
	fd := byName["Flower Dance"]
	if !fd.NeedsTranscode || fd.Ext != "flac" {
		t.Errorf("flac 应标记 NeedsTranscode: %+v", fd)
	}
	if !byName["note"].NeedsTranscode {
		t.Errorf("wav 应标记 NeedsTranscode: %+v", byName["note"])
	}
	nc := byName["夜曲"]
	if nc.Path == "" || !strings.HasSuffix(nc.Path, "nested/夜曲.mp3") {
		t.Errorf("应递归扫描子目录: %+v", nc)
	}
	if _, ok := byName["readme"]; ok {
		t.Errorf("不应收录非音频扩展名")
	}
}

func TestScanID3Title(t *testing.T) {
	// 构造一个最小 ID3v2.3 头：TIT2=测试标题, TPE1=测试歌手。
	title := "测试标题"
	artist := "测试歌手"
	frame := func(id string, text string) []byte {
		body := append([]byte{0x00}, text...) // encoding=0 (latin1/utf8 兼容)
		b := append([]byte(id), byte(len(body)>>24), byte(len(body)>>16), byte(len(body)>>8), byte(len(body)))
		return append(b, body...)
	}
	payload := append(frame("TIT2", title), frame("TPE1", artist)...)
	tag := append([]byte{'I', 'D', '3', 0x03, 0x00, 0x00}, synchsafe(len(payload))...)
	tag = append(tag, payload...)
	tag = append(tag, 0xFF, 0xFB, 0x90, 0x00) // 假的 MPEG 帧头，凑个数

	dir := t.TempDir()
	writeFiles(t, dir, map[string][]byte{"a.mp3": tag})

	lib, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	tracks := lib.Tracks()
	if len(tracks) != 1 {
		t.Fatalf("期望 1 首, 得到 %d", len(tracks))
	}
	if tracks[0].Title != title || tracks[0].Artist != artist {
		t.Errorf("应优先读取 ID3 标签: %+v", tracks[0])
	}
}

// synchsafe 编码 ID3v2 tag 大小（4 字节，每字节只用低 7 位）。
func synchsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}
}

func TestRescan(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string][]byte{"one.mp3": {1}})
	lib, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(lib.Tracks()); got != 1 {
		t.Fatalf("初始扫描期望 1 首, 得到 %d", got)
	}
	writeFiles(t, dir, map[string][]byte{"two.flac": {2}})
	if err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if got := len(lib.Tracks()); got != 2 {
		t.Fatalf("Rescan 后期望 2 首, 得到 %d", got)
	}
}

func TestSearch(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string][]byte{
		"Love Story.mp3": {1},
		"b.mp3":          {1},
	})
	// 手动构造一个带 ID3 歌手的文件，测 artist 命中。
	payload := id3Frame("TPE1", "周杰伦")
	tag := append([]byte{'I', 'D', '3', 0x03, 0x00, 0x00}, synchsafe(len(payload))...)
	tag = append(tag, payload...)
	writeFiles(t, dir, map[string][]byte{"c.mp3": tag})

	lib, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		q    string
		want int
	}{
		{"love story", 1}, // 大小写不敏感，命中 title
		{"LOVE", 1},
		{"周杰伦", 1}, // 命中 artist
		{"nomatch", 0},
		{"", 3},
	} {
		got := lib.Search(tc.q)
		if len(got) != tc.want {
			t.Errorf("Search(%q) 期望 %d, 得到 %d", tc.q, tc.want, len(got))
		}
	}
}

// id3Frame 构造单个 ID3v2.3 帧。
func id3Frame(id, text string) []byte {
	body := append([]byte{0x00}, text...)
	b := append([]byte(id), byte(len(body)>>24), byte(len(body)>>16), byte(len(body)>>8), byte(len(body)))
	return append(b, body...)
}

func TestConcurrentAccess(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string][]byte{"x.mp3": {1}, "y.mp3": {2}})
	lib, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = lib.Tracks()
			_ = lib.Search("x")
			_ = lib.Rescan()
		}()
	}
	wg.Wait()
}
