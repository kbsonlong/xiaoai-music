// Package mina 实现小爱音箱直连引擎：小米账号登录（密码/扫码）、
// 会话持久化、设备发现、ubus 播放控制。
//
// 协议逐行移植自参考实现 xiaoai-jukebox/jukebox/server.js
// 的 MinaEngine（:4516 起），每个导出函数注明来源行号。
// 禁止真实网络调用出现在测试中；全部经 httptest 桩或纯函数黄金样本。
package mina

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// 服务常量（server.js:4520-4547 MINA 表）。
const (
	// SIDAccount 是 Mina（小爱音箱）服务的 SID。
	SIDAccount = "micoapi"
	// SIDQR 是扫码登录用的 SID（米家 App 扫码）。
	SIDQR = "mijia"
	// SDKVersion 出现在登录 cookie 里。
	SDKVersion = "3.8.6"
	// OurAudioID 是推流时占用的 audio_id 哨兵值（TrackFerry 同款，
	// 用于识别「音箱在播我们的流」，server.js:4533）。
	OurAudioID = "1732418460076477549"
	// TokenLifetimeMs 是 serviceToken 有效期（12h，毫秒，server.js:4545）。
	TokenLifetimeMs int64 = 12 * 3600 * 1000
	// TokenRefreshMarginMs 是到期前主动续期余量（2h，毫秒）。
	TokenRefreshMarginMs int64 = 2 * 3600 * 1000
)

// MusicAPIModels 是需要走 player_play_music（Music API）的触屏型号；
// 其余用 player_play_url（server.js:4536-4539）。L15A 在列表内。
var MusicAPIModels = []string{
	"X08C", "X08E", "X8S", "X8F", "X4B", "LX05", "OH11", "OH2", "OH2P", "OH1P", "OH1M",
	"OH8", "OH27", "X6A", "LX04", "L05B", "L05C", "LX06", "L06A", "X08A", "X10A",
	"L15A", "L16A", "L17A",
}

// Session 是持久化到 <dataDir>/mina-session.json 的登录会话
// （server.js:4600 _saveSession 的字段结构）。
// serviceToken 12h 一换；passToken 长期有效，重启不必重登。
type Session struct {
	UserID       string `json:"userId"`
	CUserID      string `json:"cUserId,omitempty"`
	PassToken    string `json:"passToken"`
	ServiceToken string `json:"serviceToken"`
	Ssecurity    string `json:"ssecurity"`
	ObtainedAt   int64  `json:"obtainedAt"` // Unix 毫秒
	DeviceSeed   string `json:"deviceSeed"`
}

// fresh 判断 serviceToken 是否仍在有效期内（提前 2h 视为过期，
// server.js:5194 ensureToken 的 fresh 判定）。
func (s *Session) fresh(now func() int64) bool {
	return s != nil && s.ServiceToken != "" &&
		now()-s.ObtainedAt < TokenLifetimeMs-TokenRefreshMarginMs
}

// SessionStore 负责会话文件的读写（server.js:4586-4614）。
type SessionStore struct {
	path     string
	disabled bool // DataDir 为空：读写全部禁用
}

// NewSessionStore 返回指向 <dataDir>/mina-session.json 的存储；
// dataDir 为空时返回禁用态（Load=nil / Save=no-op），防止把会话
// 意外写到进程 cwd。
func NewSessionStore(dataDir string) *SessionStore {
	if dataDir == "" {
		return &SessionStore{disabled: true}
	}
	return &SessionStore{path: filepath.Join(dataDir, "mina-session.json")}
}

// Load 读取会话；文件不存在或损坏返回 nil（走重新登录，
// server.js:4591-4601 _loadSession「损坏就当没有」）。
func (st *SessionStore) Load() (*Session, error) {
	if st.disabled {
		return nil, nil
	}
	data, err := os.ReadFile(st.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, nil // 损坏就当没有
	}
	return &s, nil
}

// Save 写会话文件：目录 0700、文件 0600（server.js:4602-4611 _saveSession）。
func (st *SessionStore) Save(s *Session) error {
	if st.disabled {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(st.path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(st.path, data, 0o600)
}

// Path 返回会话文件路径（测试/诊断用）。
func (st *SessionStore) Path() string { return st.path }

// NewDeviceID 生成登录用的模拟设备 ID（32 位 hex，
// server.js:4550 minaDeviceId = crypto.randomBytes(16).toString('hex')）。
// 换一个等于换台设备，可能触发风控，必须持久化复用。
func NewDeviceID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("mina: 生成 deviceId 失败: %v", err))
	}
	return hex.EncodeToString(b)
}

// requestIDAlphabet 是 ubus requestId 的随机字符集（server.js:4554）。
const requestIDAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// NewRequestID 生成 ubus requestId：app_ios_<30 位随机小写字母数字>
// （server.js:4553-4559 minaRequestId）。
func NewRequestID() string {
	b := make([]byte, 30)
	rnd := make([]byte, 1)
	for i := range b {
		if _, err := rand.Read(rnd); err != nil {
			panic(fmt.Sprintf("mina: 生成 requestId 失败: %v", err))
		}
		b[i] = requestIDAlphabet[int(rnd[0])%len(requestIDAlphabet)]
	}
	return "app_ios_" + string(b)
}

// UATemplate 模拟米家 Android App 的 UA
// （server.js:4528-4530 uaTemplate）。
func UATemplate(deviceID string) string {
	return fmt.Sprintf("Android-7.1.1-1.0.0-ONEPLUS A3010-136-%s APP/xiaomi.smarthome APPV/62830", deviceID)
}

// ClientSign 计算 clientSign = base64(SHA1("nonce=<n>&<ssecurity>"))
// （server.js:4940-4944 / 4797 三步登录第③步；n 为大整数，保持十进制字符串）。
func ClientSign(nonce, ssecurity string) string {
	h := sha1.New()
	h.Write([]byte("nonce=" + nonce + "&" + ssecurity))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// stripXiaomiPrefix 去掉小米接口响应的 &&&START&&& 前缀
// （server.js:4561-4563 stripXiaomiPrefix）。
func stripXiaomiPrefix(text string) string {
	return strings.TrimSpace(strings.TrimPrefix(text, "&&&START&&&"))
}

// bigNonceRe 从原文提取 nonce：nonce 是超过 2^53 的大整数，
// 不能走 JSON 数字解析，必须用正则从原文抓（server.js:4565-4568 extractBigNonce）。
var bigNonceRe = regexp.MustCompile(`"nonce"\s*:\s*(\d+)`)

// ExtractBigNonce 返回原文中的 nonce 十进制字符串；找不到返回空串。
func ExtractBigNonce(text string) string {
	m := bigNonceRe.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	return m[1]
}

// CookieJar 是保序 cookie 集合，模拟 JS 端 Map 语义
// （server.js:4667-4681 _collectCookies/_cookieHeader）。
type CookieJar struct {
	m map[string]string
	// order 保持插入顺序，让 Cookie 头稳定可复现（黄金样本测试依赖）。
	order []string
}

// NewCookieJar 返回空 jar。
func NewCookieJar() *CookieJar {
	return &CookieJar{m: make(map[string]string)}
}

// Set 收集一个 Set-Cookie 行里的 name=value（忽略属性段）。
func (j *CookieJar) Set(name, value string) {
	if _, ok := j.m[name]; !ok {
		j.order = append(j.order, name)
	}
	j.m[name] = value
}

// Collect 从 Set-Cookie 原始头列表收集 cookie
// （server.js:4668-4676 _collectCookies：取第一个 '=' 前为 name，
// 分号前为 value）。
func (j *CookieJar) Collect(setCookieLines []string) {
	for _, line := range setCookieLines {
		idx := strings.Index(line, "=")
		if idx < 1 {
			continue
		}
		name := strings.TrimSpace(line[:idx])
		rest := line[idx+1:]
		if seg := strings.SplitN(rest, ";", 2)[0]; seg != "" {
			j.Set(name, seg)
		}
	}
}

// Get 返回 cookie 值。
func (j *CookieJar) Get(name string) string { return j.m[name] }

// Header 渲染 Cookie 头（k=v; k=v，按插入序）。
func (j *CookieJar) Header() string {
	parts := make([]string, 0, len(j.order))
	for _, k := range j.order {
		parts = append(parts, k+"="+j.m[k])
	}
	return strings.Join(parts, "; ")
}
