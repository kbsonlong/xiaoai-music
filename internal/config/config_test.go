package config

import (
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if c.Port != 58093 {
		t.Errorf("Port = %d, want 58093", c.Port)
	}
	if c.PublicBase != "http://192.168.3.18:58093" {
		t.Errorf("PublicBase = %q", c.PublicBase)
	}
	if c.MusicDir != "./data/music" {
		t.Errorf("MusicDir = %q", c.MusicDir)
	}
	if c.DataDir != "./data/jukebox" {
		t.Errorf("DataDir = %q", c.DataDir)
	}
	if c.Volume != 15 {
		t.Errorf("Volume = %d, want 15", c.Volume)
	}
	if c.VoicePollInterval != 3*time.Second {
		t.Errorf("VoicePollInterval = %v", c.VoicePollInterval)
	}
	if c.StatusPollInterval != 10*time.Second {
		t.Errorf("StatusPollInterval = %v", c.StatusPollInterval)
	}
	if c.DeviceUUID != "" {
		t.Errorf("DeviceUUID = %q, want empty", c.DeviceUUID)
	}
}

func setenv(t *testing.T, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func TestEnvOverrides(t *testing.T) {
	setenv(t, map[string]string{
		"XM_PORT":        "60000",
		"XM_PUBLIC_BASE": "http://10.0.0.5:60000",
		"XM_MUSIC_DIR":   "/music",
		"XM_DATA_DIR":    "/state",
		"XM_DEVICE_UUID": "abc-123",
		"XM_VOLUME":      "30",
	})
	c, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if c.Port != 60000 || c.PublicBase != "http://10.0.0.5:60000" ||
		c.MusicDir != "/music" || c.DataDir != "/state" ||
		c.DeviceUUID != "abc-123" || c.Volume != 30 {
		t.Fatalf("override mismatch: %+v", c)
	}
}

func TestVolumeOutOfRange(t *testing.T) {
	t.Setenv("XM_VOLUME", "101")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for XM_VOLUME=101")
	}
	t.Setenv("XM_VOLUME", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for XM_VOLUME=-1")
	}
}

func TestBadInt(t *testing.T) {
	t.Setenv("XM_PORT", "not-a-number")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for XM_PORT=not-a-number")
	}
}

func TestPollIntervalBounds(t *testing.T) {
	t.Setenv("XM_VOICE_POLL_SECONDS", "0")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for XM_VOICE_POLL_SECONDS=0")
	}
	t.Setenv("XM_VOICE_POLL_SECONDS", "5")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if c.VoicePollInterval != 5*time.Second {
		t.Errorf("VoicePollInterval = %v, want 5s", c.VoicePollInterval)
	}
}
