// Package config loads service configuration from environment variables.
//
// All settings have sensible defaults for the target deployment
// (Mac mini, 192.168.3.18). Secrets (Xiaomi credentials) are NOT part of
// Config; they live in the mina session file and are entered at runtime.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

// Config holds all runtime settings for xiaoai-music.
type Config struct {
	// Port is the HTTP listen port (API + web UI + /audio streams).
	Port int
	// PublicBase is the base URL the speaker uses to reach this service,
	// e.g. http://192.168.3.18:58093. Must be LAN-reachable from the speaker.
	PublicBase string
	// MusicDir is the local library root (scanned at startup).
	MusicDir string
	// DataDir holds runtime state (mina-session.json, fail cache).
	DataDir string
	// DeviceUUID selects the target speaker. Empty = auto-discover first device.
	DeviceUUID string
	// Volume is applied before each push (xiaomi volume 0-30 scale... note:
	// L15A uses 0-100; keep raw value, clamped 0-100).
	Volume int
	// VoicePollInterval is the conversation-record polling period.
	VoicePollInterval time.Duration
	// StatusPollInterval is the play-status polling period (queue advance).
	StatusPollInterval time.Duration
	// MinaUsername / MinaPassword: optional Xiaomi account login.
	// Empty = QR login only (preferred; credentials never persisted).
	MinaUsername string
	MinaPassword string
	// AgentHookURL 是未识别语音指令的转发地址（Hermes webhook 路由）。
	// Empty = 不转发（语音仅走内置 Parser）。
	AgentHookURL string
	// AgentHookSecret 是 webhook 路由的 HMAC secret（generic V2 签名）。
	AgentHookSecret string
}

// Load builds a Config from XM_* environment variables, applying defaults.
func Load() (*Config, error) {
	c := &Config{
		Port:               58093,
		PublicBase:         "http://192.168.3.18:58093",
		MusicDir:           "./data/music",
		DataDir:            "./data/jukebox",
		DeviceUUID:         "",
		Volume:             15,
		VoicePollInterval:  3 * time.Second,
		StatusPollInterval: 10 * time.Second,
	}

	var err error
	if c.Port, err = envInt("XM_PORT", c.Port); err != nil {
		return nil, err
	}
	if c.Volume, err = envInt("XM_VOLUME", c.Volume); err != nil {
		return nil, err
	}
	if c.Volume < 0 || c.Volume > 100 {
		return nil, fmt.Errorf("XM_VOLUME out of range [0,100]: %d", c.Volume)
	}
	if v, err := envInt("XM_VOICE_POLL_SECONDS", int(c.VoicePollInterval/time.Second)); err != nil {
		return nil, err
	} else if v < 1 {
		return nil, fmt.Errorf("XM_VOICE_POLL_SECONDS must be >= 1")
	} else {
		c.VoicePollInterval = time.Duration(v) * time.Second
	}
	if v, err := envInt("XM_STATUS_POLL_SECONDS", int(c.StatusPollInterval/time.Second)); err != nil {
		return nil, err
	} else if v < 1 {
		return nil, fmt.Errorf("XM_STATUS_POLL_SECONDS must be >= 1")
	} else {
		c.StatusPollInterval = time.Duration(v) * time.Second
	}

	c.PublicBase = envStr("XM_PUBLIC_BASE", c.PublicBase)
	c.MusicDir = envStr("XM_MUSIC_DIR", c.MusicDir)
	c.DataDir = envStr("XM_DATA_DIR", c.DataDir)
	c.DeviceUUID = envStr("XM_DEVICE_UUID", c.DeviceUUID)
	c.MinaUsername = envStr("XM_MINA_USERNAME", "")
	c.MinaPassword = os.Getenv("XM_MINA_PASSWORD")
	c.AgentHookURL = envStr("XM_AGENT_HOOK_URL", "")
	c.AgentHookSecret = os.Getenv("XM_AGENT_HOOK_SECRET")
	return c, nil
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}
