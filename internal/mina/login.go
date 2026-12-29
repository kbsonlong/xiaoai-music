package mina

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 登录错误码→可读原因（server.js:4946-4950）。
var loginErrReasons = map[int]string{
	70016: "账号或密码错误",
	70002: "账号不存在",
	87001: "验证码错误",
}

// ErrNeedCaptcha 表示小米要求图形验证码（server.js:4925-4943）。
// v1 简化：上抛图片 base64 由前端转交用户；不做 ick 中间态轮转
// （ deviation：参考实现支持验证码重试轮转，v1 建议直接改用扫码登录）。
type ErrNeedCaptcha struct {
	ImageB64 string
	Code     int
}

func (e *ErrNeedCaptcha) Error() string { return "小米要求图形验证码" }

// ErrNeedVerify 表示小米要求短信/邮箱二次验证（server.js:4963-4971）。
type ErrNeedVerify struct {
	NotificationURL string
	Account         string
}

func (e *ErrNeedVerify) Error() string { return "小米要求短信/邮箱二次验证" }

// ErrReloginRequired 表示 passToken 已死且无密码凭据（扫码账号），
// 必须重新扫码（server.js:5205-5207）。
var ErrReloginRequired = errors.New("小米账号登录已过期，请重新扫码登录")

// rawGet 发一个带 UA/cookie 的 GET，返回响应与去前缀后的解析 JSON
// （server.js:4700-4713 rawGet）。
func (e *Engine) rawGet(ctx context.Context, rawURL, ua, cookie string) (*http.Response, string, map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", nil, err
	}
	req.Header.Set("User-Agent", ua)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return nil, "", nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp, "", nil, err
	}
	text := string(body)
	j := map[string]any{}
	if s := stripXiaomiPrefix(text); s != "" {
		_ = json.Unmarshal([]byte(s), &j)
	}
	return resp, text, j, nil
}

// followRedirects 手动跟随重定向链（最多 10 跳），全程带 cookie jar，
// 返回最后一跳（server.js:4683-4699 _followRedirects）。
// HTTP 客户端被配置为不自动跟随（CheckRedirect→ErrUseLastResponse）。
func (e *Engine) followRedirects(ctx context.Context, rawURL string, jar *CookieJar, ua string) (*http.Response, error) {
	cur := rawURL
	var resp *http.Response
	for hop := 0; hop < 10; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cur, nil)
		if err != nil {
			return resp, err
		}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Cookie", jar.Header())
		resp, err = e.HTTP.Do(req)
		if err != nil {
			return resp, err
		}
		jar.Collect(resp.Header.Values("Set-Cookie"))
		loc := resp.Header.Get("Location")
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && loc != "" {
			abs, err := absoluteURL(cur, loc)
			if err != nil {
				return resp, err
			}
			cur = abs
			continue
		}
		return resp, nil
	}
	return resp, nil
}

// absoluteURL 以 base 为基准解析可能相对的 location。
func absoluteURL(base, loc string) (string, error) {
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	r, err := b.Parse(loc)
	if err != nil {
		return "", err
	}
	return r.String(), nil
}

// serviceLoginJSON 第①步：GET /pass/serviceLogin 拿 _sign/qs/callback
// （server.js:4975-4979 / 4727-4731）。
func (e *Engine) serviceLoginJSON(ctx context.Context, jar *CookieJar, sid string) (sign, qs, callback string, raw string, err error) {
	ua := e.deviceUA()
	endpoint := fmt.Sprintf("%s/pass/serviceLogin?sid=%s&_json=true", e.AccountBase, sid)
	resp, raw, j, err := e.rawGet(ctx, endpoint, ua, jar.Header())
	if err != nil {
		return "", "", "", "", err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	jar.Collect(resp.Header.Values("Set-Cookie"))
	sign = str(j["_sign"])
	qs = str(j["qs"])
	callback = str(j["callback"])
	return sign, qs, callback, raw, nil
}

// ExchangeServiceToken 用已有凭据（passToken/userId/cUserId）换取
// Mina serviceToken 并保存会话（server.js:4788-4836 _exchangeQrSession /
// 5153-5202 passToken 续期同一条路）。任一步失败返回错误。
func (e *Engine) ExchangeServiceToken(jar *CookieJar) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ua := e.deviceUA()

	resp, raw1, j1, err := e.rawGet(ctx, fmt.Sprintf("%s/pass/serviceLogin?sid=%s&_json=true", e.AccountBase, SIDAccount), ua, jar.Header())
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	jar.Collect(resp.Header.Values("Set-Cookie"))

	if intOf(j1["code"]) != 0 || str(j1["location"]) == "" {
		return fmt.Errorf("换取小米令牌失败：code=%v%s", j1["code"], descSuffix(j1))
	}
	nonce := ExtractBigNonce(raw1)
	if nonce == "" {
		nonce = str(j1["nonce"])
	}
	if nonce == "" || str(j1["ssecurity"]) == "" {
		return errors.New("换取小米令牌缺少 nonce/ssecurity")
	}

	sign := ClientSign(nonce, str(j1["ssecurity"]))
	sep := "?"
	if strings.Contains(str(j1["location"]), "?") {
		sep = "&"
	}
	final := fmt.Sprintf("%s%s_userIdNeedEncrypt=true&clientSign=%s", str(j1["location"]), sep, url.QueryEscape(sign))
	if _, err := e.followRedirects(ctx, final, jar, ua); err != nil {
		return err
	}
	token := jar.Get("serviceToken")
	if token == "" {
		return errors.New("小米未返回 serviceToken")
	}

	sess := &Session{
		UserID:       firstNonEmpty(str(j1["userId"]), jar.Get("userId")),
		CUserID:      firstNonEmpty(str(j1["cUserId"]), jar.Get("cUserId")),
		PassToken:    firstNonEmpty(jar.Get("passToken"), jar.Get("passToken")),
		ServiceToken: token,
		Ssecurity:    str(j1["ssecurity"]),
		ObtainedAt:   e.Now(),
		DeviceSeed:   e.DeviceSeed(),
	}
	e.saveSession(sess)
	return nil
}

// LoginWithPassword 三步密码登录（server.js:4975-5000 _loginWithPassword）：
// ① GET serviceLogin 拿表单参数 ② POST serviceLoginAuth2（user+MD5(pwd) 大写 hex）
// ③ clientSign+重定向链收 serviceToken。
func (e *Engine) LoginWithPassword() error {
	if e.Username == "" || e.Password == "" {
		return errors.New("未配置小米账号密码（XM_MINA_USERNAME/XM_MINA_PASSWORD）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	jar := NewCookieJar()
	jar.Set("sdkVersion", SDKVersion)
	jar.Set("deviceId", e.DeviceSeed())
	ua := e.deviceUA()

	// ①
	_, _, callback, qs, sign := "", "", "", "", ""
	s, q, c, _, err := e.serviceLoginJSON(ctx, jar, SIDAccount)
	if err != nil {
		return err
	}
	sign, qs, callback = s, q, c

	// ② 提交账号 + MD5(密码) 大写（server.js:4983-4990）
	sum := md5.Sum([]byte(e.Password))
	form := url.Values{
		"user":     {e.Username},
		"hash":     {strings.ToUpper(hex.EncodeToString(sum[:]))},
		"callback": {callback},
		"sid":      {SIDAccount},
		"qs":       {qs},
		"_sign":    {sign},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/pass/serviceLoginAuth2?_json=true", e.AccountBase),
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Cookie", jar.Header())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp2, err := e.HTTP.Do(req)
	if err != nil {
		return err
	}
	body2 := readAll(resp2.Body)
	jar.Collect(resp2.Header.Values("Set-Cookie"))
	j2 := map[string]any{}
	_ = json.Unmarshal([]byte(stripXiaomiPrefix(body2)), &j2)

	// 图形验证码（server.js:4925-4943）
	if cu := str(j2["captchaUrl"]); cu != "" {
		imgB64 := e.fetchCaptcha(ctx, jar, ua, cu)
		return &ErrNeedCaptcha{ImageB64: imgB64, Code: intOf(j2["code"])}
	}
	if code := intOf(j2["code"]); code != 0 {
		why := loginErrReasons[code]
		if why == "" {
			why = fmt.Sprintf("code=%d", code)
		}
		return fmt.Errorf("小米账号登录失败：%s%s", why, descSuffix(j2))
	}
	// 二次验证（server.js:4963-4971）
	if nu := str(j2["notificationUrl"]); nu != "" {
		return &ErrNeedVerify{NotificationURL: nu, Account: e.Username}
	}
	if str(j2["location"]) == "" {
		return errors.New("小米登录响应缺少 location")
	}

	// ③ clientSign + 重定向链收 serviceToken（server.js:4993-5003）
	nonce := ExtractBigNonce(body2)
	if nonce == "" {
		nonce = str(j2["nonce"])
	}
	if nonce == "" || str(j2["ssecurity"]) == "" {
		return errors.New("小米登录响应缺少 nonce/ssecurity")
	}
	sign3 := ClientSign(nonce, str(j2["ssecurity"]))
	sep := "?"
	if strings.Contains(str(j2["location"]), "?") {
		sep = "&"
	}
	final := fmt.Sprintf("%s%s_userIdNeedEncrypt=true&clientSign=%s", str(j2["location"]), sep, url.QueryEscape(sign3))
	if _, err := e.followRedirects(ctx, final, jar, ua); err != nil {
		return err
	}
	if jar.Get("serviceToken") == "" {
		return errors.New("登录重定向链未返回 serviceToken")
	}

	e.saveSession(&Session{
		UserID:       firstNonEmpty(str(j2["userId"]), jar.Get("userId")),
		CUserID:      firstNonEmpty(str(j2["cUserId"]), jar.Get("cUserId")),
		PassToken:    jar.Get("passToken"),
		ServiceToken: jar.Get("serviceToken"),
		Ssecurity:    str(j2["ssecurity"]),
		ObtainedAt:   e.Now(),
		DeviceSeed:   e.DeviceSeed(),
	})
	return nil
}

// fetchCaptcha 拉验证码图转 base64，尽力而为（失败返回空串）。
func (e *Engine) fetchCaptcha(ctx context.Context, jar *CookieJar, ua, captchaURL string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, captchaURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Cookie", jar.Header())
	r, err := e.HTTP.Do(req)
	if err != nil {
		return ""
	}
	defer r.Body.Close()
	jar.Collect(r.Header.Values("Set-Cookie"))
	return base64Of(r.Body)
}

// ---- 扫码登录（server.js:4700-4786 startQrLogin / pollQrLogin）----

// QRStart 是 StartQRLogin 的返回：二维码 data URL（可能为空，此时用
// LoginURL 自行渲染）与有效期秒数。
type QRStart struct {
	QRImage      string // data:image/png;base64,... 可为空
	LoginURL     string
	ExpiresInSec int
}

type pendingQR struct {
	loginURL  string
	pollURL   string
	cookie    string
	expiresAt int64
}

// StartQRLogin 启动扫码登录：拿登录二维码（米家 App 扫）。
// deviation：参考实现有内置 qrcode SVG 兜底，v1 无第三方库，仅透传
// 官方图片或 LoginURL。
func (e *Engine) StartQRLogin() (*QRStart, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	jar := NewCookieJar()
	jar.Set("sdkVersion", SDKVersion)
	jar.Set("deviceId", e.DeviceSeed())
	ua := e.deviceUA()

	sign, qs, callback, _, err := e.serviceLoginJSON(ctx, jar, SIDQR)
	if err != nil {
		return nil, err
	}
	if sign == "" || qs == "" || callback == "" {
		return nil, errors.New("获取登录参数失败（可能被限流，稍后重试）")
	}

	q := url.Values{
		"_qrsize":  {"240"},
		"qs":       {qs},
		"sid":      {SIDQR},
		"_sign":    {sign},
		"callback": {callback},
		"_json":    {"true"},
		"_dc":      {fmt.Sprintf("%d", e.Now())},
	}
	resp, _, j, err := e.rawGet(ctx, fmt.Sprintf("%s/longPolling/loginUrl?%s", e.AccountBase, q.Encode()), ua, jar.Header())
	if err != nil {
		return nil, err
	}
	jar.Collect(resp.Header.Values("Set-Cookie"))
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if intOf(j["code"]) != 0 {
		return nil, fmt.Errorf("获取登录二维码失败：code=%v%s", j["code"], descSuffix(j))
	}
	imageURL := str(j["qr"])
	loginURL := str(j["loginUrl"])
	pollURL := str(j["lp"])
	if pollURL == "" || (imageURL == "" && loginURL == "") {
		return nil, errors.New("获取登录二维码失败：响应缺少必要字段")
	}

	ttl := int64(intOf(j["timeout"]))
	if ttl <= 0 || ttl > 600 {
		ttl = 120
	}
	e.mu.Lock()
	e.pendingQR = &pendingQR{loginURL: loginURL, pollURL: pollURL, cookie: jar.Header(), expiresAt: e.Now() + ttl*1000}
	e.mu.Unlock()

	// 拉官方二维码图转 data URL（server.js:4747-4767）
	qrImage := ""
	if imageURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
		if err == nil {
			req.Header.Set("User-Agent", ua)
			ir, err := e.HTTP.Do(req)
			if err == nil {
				ct := strings.TrimSpace(strings.SplitN(ir.Header.Get("Content-Type"), ";", 2)[0])
				if ir.StatusCode == 200 && imageCTRe.MatchString(ct) {
					qrImage = "data:" + ct + ";base64," + base64Of(io.LimitReader(ir.Body, 1<<20))
				}
				ir.Body.Close()
			}
		}
	}
	return &QRStart{QRImage: qrImage, LoginURL: loginURL, ExpiresInSec: int(ttl)}, nil
}

// imageCTRe 匹配允许的二维码图片 content-type（server.js:4755）。
var imageCTRe = regexpMustCompile(`^image/(png|jpe?g|gif|webp)$`)

// QRState 是扫码轮询状态。
type QRState string

const (
	QRWaiting QRState = "waiting"
	QRExpired QRState = "expired"
	QRDone    QRState = "done"
	QRFailed  QRState = "failed"
)

// QRStatus 是 PollQRLogin 的返回。
type QRStatus struct {
	State QRState
	Error string
}

// PollQRLogin 轮询扫码状态（长轮询一次可挂 30+ 秒）。手机确认后拿到
// passToken，立即换成 Mina serviceToken 并落盘（server.js:4770-4786）。
func (e *Engine) PollQRLogin() QRStatus {
	e.mu.Lock()
	qr := e.pendingQR
	e.mu.Unlock()
	if qr == nil {
		return QRStatus{State: QRExpired, Error: "没有进行中的扫码登录，请刷新二维码"}
	}
	if e.Now() > qr.expiresAt {
		e.mu.Lock()
		e.pendingQR = nil
		e.mu.Unlock()
		return QRStatus{State: QRExpired, Error: "二维码已过期，请刷新"}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, qr.pollURL, nil)
	if err != nil {
		return QRStatus{State: QRFailed, Error: err.Error()}
	}
	req.Header.Set("User-Agent", e.deviceUA())
	if qr.cookie != "" {
		req.Header.Set("Cookie", qr.cookie)
	}
	r, err := e.HTTP.Do(req)
	if err != nil {
		// 服务端把连接挂住或瞬时网络错误：仍算等待，下一轮继续
		// （server.js:4778-4781）
		return QRStatus{State: QRWaiting}
	}
	body := readAll(r.Body)
	if r.StatusCode == 403 {
		e.mu.Lock()
		e.pendingQR = nil
		e.mu.Unlock()
		return QRStatus{State: QRExpired, Error: "二维码已过期，请刷新"}
	}
	if r.StatusCode >= 400 {
		return QRStatus{State: QRFailed, Error: fmt.Sprintf("查询扫码状态失败：HTTP %d", r.StatusCode)}
	}
	m := map[string]any{}
	if err := json.Unmarshal([]byte(stripXiaomiPrefix(body)), &m); err != nil {
		return QRStatus{State: QRWaiting}
	}
	if intOf(m["code"]) != 0 {
		return QRStatus{State: QRFailed, Error: fmt.Sprintf("查询扫码状态失败：code=%v%s", m["code"], descSuffix(m))}
	}
	// Xiaomi has returned these fields both at the top level and inside
	// data/result across account endpoints. Keep the poll tolerant of either
	// shape, and of userId being encoded as a JSON number.
	for _, key := range []string{"data", "result"} {
		if nested, ok := m[key].(map[string]any); ok {
			for field, value := range nested {
				if _, exists := m[field]; !exists {
					m[field] = value
				}
			}
		}
	}
	passToken := str(m["passToken"])
	userID := qrString(m["userId"])
	if passToken == "" || userID == "" {
		return QRStatus{State: QRWaiting}
	}

	cUserID := qrString(m["cUserId"])
	e.mu.Lock()
	e.pendingQR = nil
	e.mu.Unlock()

	jar := NewCookieJar()
	jar.Set("passToken", passToken)
	jar.Set("userId", userID)
	if cUserID != "" {
		jar.Set("cUserId", cUserID)
	}
	jar.Set("deviceId", e.DeviceSeed())
	jar.Set("sdkVersion", SDKVersion)
	if err := e.ExchangeServiceToken(jar); err != nil {
		return QRStatus{State: QRFailed, Error: err.Error()}
	}
	return QRStatus{State: QRDone}
}

func qrString(v any) string {
	switch value := v.(type) {
	case string:
		return value
	case float64:
		return fmt.Sprintf("%.0f", value)
	default:
		return ""
	}
}

// RefreshWithPassToken 用长期 passToken 换新 serviceToken（比密码重登
// 温和；token 到期优先走这条，server.js:5152-5202）。
func (e *Engine) RefreshWithPassToken(sess *Session) bool {
	if sess == nil || sess.PassToken == "" {
		return false
	}
	jar := NewCookieJar()
	jar.Set("passToken", sess.PassToken)
	if sess.UserID != "" {
		jar.Set("userId", sess.UserID)
	}
	if sess.CUserID != "" {
		jar.Set("cUserId", sess.CUserID)
	}
	jar.Set("deviceId", e.DeviceSeed())
	jar.Set("sdkVersion", SDKVersion)
	if err := e.ExchangeServiceToken(jar); err != nil {
		return false
	}
	return true
}
