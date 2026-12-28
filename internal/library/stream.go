package library

import (
	"net/http"
	"path/filepath"
	"strings"
)

// contentTypeByExt 把音频扩展名映射到 HTTP Content-Type；
// http.ServeContent 自带 Range 断点续传支持，这里只需把类型定准。
var contentTypeByExt = map[string]string{
	"mp3":  "audio/mpeg",
	"flac": "audio/flac",
	"m4a":  "audio/mp4",
	"wav":  "audio/wav",
	"aac":  "audio/aac",
}

// AudioHandler 返回 /audio/<文件名> 的流媒体 handler。
// 用 http.ServeFile 承载（内置 Range/206、If-Range、Last-Modified 等），
// 并在进入 ServeFile 之前做严格的文件名校验，杜绝路径穿越。
func (l *Library) AudioHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// r.URL.Path 已是 URL 解码后的值，"%2e%2e" 这类编码穿越会现出原形。
		const prefix = "/audio/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.Error(w, "非法路径", http.StatusBadRequest)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, prefix)
		// 只允许单段纯文件名：拒绝空名、".."、目录分隔符与绝对路径。
		if name == "" ||
			strings.Contains(name, "..") ||
			strings.ContainsAny(name, `/\`) ||
			filepath.IsAbs(name) {
			http.Error(w, "非法路径", http.StatusBadRequest)
			return
		}

		if ct, ok := contentTypeByExt[strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")]; ok {
			w.Header().Set("Content-Type", ct)
		}
		http.ServeFile(w, r, filepath.Join(l.dir, name))
	})
}
