package library

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStreamServesFile(t *testing.T) {
	dir := t.TempDir()
	data := []byte("0123456789")
	p := filepath.Join(dir, "song.mp3")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	lib, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}

	// 完整请求
	rec := httptest.NewRecorder()
	lib.AudioHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/audio/song.mp3", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200, 得到 %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/mpeg" {
		t.Errorf("Content-Type 期望 audio/mpeg, 得到 %q", ct)
	}
	if rec.Body.String() != string(data) {
		t.Errorf("正文不匹配: %q", rec.Body.String())
	}
}

func TestStreamRange(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "song.mp3"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, _ := New(dir)

	req := httptest.NewRequest("GET", "/audio/song.mp3", nil)
	req.Header.Set("Range", "bytes=2-5")
	rec := httptest.NewRecorder()
	lib.AudioHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("Range 请求期望 206, 得到 %d", rec.Code)
	}
	if rec.Body.String() != "2345" {
		t.Errorf("Range 正文期望 2345, 得到 %q", rec.Body.String())
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 2-5/10" {
		t.Errorf("Content-Range 错误: %q", cr)
	}
}

func TestStreamContentTypes(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.flac", "b.m4a", "c.wav"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte{1}, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib, _ := New(dir)
	want := map[string]string{
		"a.flac": "audio/flac",
		"b.m4a":  "audio/mp4",
		"c.wav":  "audio/wav",
	}
	for name, ct := range want {
		rec := httptest.NewRecorder()
		lib.AudioHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/audio/"+name, nil))
		if got := rec.Header().Get("Content-Type"); got != ct {
			t.Errorf("%s Content-Type 期望 %q, 得到 %q", name, ct, got)
		}
	}
}

func TestStreamRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ok.mp3"), []byte{1}, 0o644); err != nil {
		t.Fatal(err)
	}
	// 库外的一个"机密"文件，遍历攻击不应能读到它。
	secret := filepath.Join(dir, "secret.mp3")
	if err := os.WriteFile(secret, []byte("top secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	outer := filepath.Dir(dir)
	if err := os.WriteFile(filepath.Join(outer, "outside.mp3"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, _ := New(dir)

	for _, path := range []string{
		"/audio/../secret.mp3",
		"/audio/..%2Fsecret.mp3",
		"/audio/%2e%2e%2fsecret.mp3",
		"/audio/....//secret.mp3",
		"/audio/",
		"/audio",
		"/audio/missing.mp3",
	} {
		rec := httptest.NewRecorder()
		lib.AudioHandler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code < 400 {
			t.Errorf("GET %s 期望 4xx/5xx, 得到 %d body=%q", path, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "top secret") || strings.Contains(rec.Body.String(), "outside") {
			t.Errorf("GET %s 泄露了库外文件内容", path)
		}
	}
}
