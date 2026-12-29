// Package agent 把音箱侧未识别的语音指令异步转发给 Hermes webhook
// 路由（大脑在 Agent 侧，Go 服务不依赖任何 LLM key）。
// 签名对齐 Hermes generic V2：
//
//	X-Webhook-Timestamp  = unix 秒
//	X-Webhook-Signature-V2 = hex(HMAC-SHA256(secret, ts + "." + body))
package agent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"
)

// Hook 是 Hermes webhook 转发器。零值不可用；URL 为空时 Notify 是 no-op
// （未配置大脑时语音行为与 Phase B 之前完全一致）。
type Hook struct {
	// URL 是 webhook 入站地址，如 http://127.0.0.1:8644/webhooks/xiaoai-agent。
	URL string
	// Secret 是路由的 HMAC secret（hermes webhook subscribe 生成）。
	Secret string
	// MinRunes 是转发的最小文本长度（rune 数），过滤"小爱同学"之类
	// 唤醒词碎片。零值取默认 2。
	MinRunes int
	// HTTP 可注入测试客户端；nil 时用带 10s 超时的默认值。
	HTTP *http.Client
	// Logf 可注入日志；nil 时用 log.Printf。
	Logf func(format string, args ...any)
}

// notifyTimeout 是单次转发硬超时：Hermes 处理是异步的，这里只等入站
// 接收确认，不等问题回答。
const notifyTimeout = 10 * time.Second

// payload 是 webhook 请求体。字段名对齐 Hermes --prompt 模板的
// {dot.notation} 引用（{text} / {device}）。
type payload struct {
	Text   string `json:"text"`
	Device string `json:"device"`
	Source string `json:"source"`
	Ts     int64  `json:"ts"`
}

// Enabled 报告是否配置了大脑地址。
func (h *Hook) Enabled() bool { return h != nil && h.URL != "" }

// Notify 异步转发一条未识别语音。永不阻塞调用方（轮询 goroutine）：
// 网络与签名都在 goroutine 里做，失败只记日志。
func (h *Hook) Notify(text, device string) {
	if !h.Enabled() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
		defer cancel()
		if err := h.notify(ctx, text, device); err != nil {
			h.logf("agent 转发失败: %v", err)
		}
	}()
}

// notify 同步执行过滤 + 签名 + POST（测试直连此方法）。
func (h *Hook) notify(ctx context.Context, text, device string) error {
	min := h.MinRunes
	if min <= 0 {
		min = 2
	}
	if utf8.RuneCountInString(text) < min {
		return nil // 唤醒词碎片，静默丢弃
	}
	body, err := json.Marshal(payload{
		Text:   text,
		Device: device,
		Source: "xiaoai-voice",
		Ts:     time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(h.Secret))
	mac.Write([]byte(ts))
	mac.Write([]byte{'.'})
	mac.Write(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Webhook-Timestamp", ts)
	req.Header.Set("X-Webhook-Signature-V2", hex.EncodeToString(mac.Sum(nil)))
	client := h.HTTP
	if client == nil {
		client = &http.Client{Timeout: notifyTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errHTTPStatus(resp.StatusCode)
	}
	return nil
}

// errHTTPStatus 把非 2xx 包成可读错误（避免引入 fmt 之外的状态耦合）。
func errHTTPStatus(code int) error {
	return &httpError{code: code}
}

type httpError struct{ code int }

func (e *httpError) Error() string { return "webhook HTTP " + strconv.Itoa(e.code) }

func (h *Hook) logf(format string, args ...any) {
	if h.Logf != nil {
		h.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}
