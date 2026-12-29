package agent

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestNotifySignatureAndPayload 校验签名头与请求体符合 Hermes generic V2。
func TestNotifySignatureAndPayload(t *testing.T) {
	var gotSig, gotTS, gotBody string
	var gotCT string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get("X-Webhook-Signature-V2")
		gotTS = r.Header.Get("X-Webhook-Timestamp")
		gotCT = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
	}))
	defer ts.Close()
	h := &Hook{URL: ts.URL, Secret: "s3cret"}
	if !h.Enabled() {
		t.Fatal("应处于启用状态")
	}
	if err := h.notify(context.Background(), "今天天气怎么样", "L15A"); err != nil {
		t.Fatalf("notify: %v", err)
	}
	// 重算签名比对。
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write([]byte(gotTS))
	mac.Write([]byte{'.'})
	mac.Write([]byte(gotBody))
	want := hex.EncodeToString(mac.Sum(nil))
	if gotSig != want {
		t.Fatalf("签名不符: got %s want %s", gotSig, want)
	}
	if _, err := strconv.ParseInt(gotTS, 10, 64); err != nil {
		t.Fatalf("时间戳非法: %q", gotTS)
	}
	if !strings.HasPrefix(gotCT, "application/json") {
		t.Fatalf("Content-Type 不符: %q", gotCT)
	}
	var p payload
	if err := json.Unmarshal([]byte(gotBody), &p); err != nil {
		t.Fatalf("payload 非法: %v", err)
	}
	if p.Text != "今天天气怎么样" || p.Device != "L15A" || p.Source != "xiaoai-voice" {
		t.Fatalf("payload 字段不符: %+v", p)
	}
}

// TestNotifyFiltersShortText 校验短文本（唤醒词碎片）静默丢弃。
func TestNotifyFiltersShortText(t *testing.T) {
	called := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
	}))
	defer ts.Close()
	h := &Hook{URL: ts.URL, Secret: "k"}
	for _, text := range []string{"", "小", "嘿"} {
		if err := h.notify(context.Background(), text, "d"); err != nil {
			t.Fatalf("notify(%q): %v", text, err)
		}
	}
	if called {
		t.Fatal("短文本不应转发")
	}
	// 两个 rune 的正常词应转发。
	if err := h.notify(context.Background(), "讲个笑话", "d"); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if !called {
		t.Fatal("正常文本应转发")
	}
}

// TestNotifyDisabled 校验未配置 URL 时 Enabled=false 且 Notify 不 panic。
func TestNotifyDisabled(t *testing.T) {
	h := &Hook{}
	if h.Enabled() {
		t.Fatal("空 URL 不应启用")
	}
	h.Notify("随便什么", "d") // no-op，不应 panic
	var nilHook *Hook
	nilHook.Notify("同样安全", "d")
}

// TestNotifyAsyncFailsSilently 校验异步转发对下游错误只记日志不 panic。
func TestNotifyAsyncFailsSilently(t *testing.T) {
	h := &Hook{
		URL:    "http://127.0.0.1:1/nope", // 端口 1 必拒连
		Secret: "k",
		Logf:   func(string, ...any) {}, // 静音
	}
	h.Notify("帮我查一下明天天气", "d")
	// 给 goroutine 一点时间跑完（失败路径），不 panic 即通过。
	time.Sleep(200 * time.Millisecond)
}
