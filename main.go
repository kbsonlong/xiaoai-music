// xiaoai-music: single-binary music service for Xiaomi XiaoAI speakers.
//
// Combines the jukebox (local library + online sources + web/API requests)
// with voice triggering (polling the speaker conversation log) behind one
// playback arbiter, so there is exactly one component ever pushing streams
// to the speaker.
package main

import (
	"encoding/json"
	"log"
	"net/http"

	"github.com/kbsonlong/xiaoai-music/internal/config"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	log.Printf("xiaoai-music starting on :%d (public base %s)", cfg.Port, cfg.PublicBase)

	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": "xiaoai-music"})
	})
	addr := ":" + itoa(cfg.Port)
	log.Fatal(http.ListenAndServe(addr, nil))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
