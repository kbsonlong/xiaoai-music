package mina

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	goldMD5     = "195F19B835EFE9F0B7B4E276EF1A8515" // md5("p@ss") 大写
	goldSignBig = "JLi8Elnb9Y4D/0ZDYkUOof2PioA="     // clientSign(nonce=18446744073709551616, ssecurity=sec)
)

// accountStub 是小米账号服务桩：按场景开关各端点行为。
type accountStub struct {
	mu           sync.Mutex
	authCode     int    // serviceLoginAuth2 返回 code（0=成功）
	extraAuth    string // 额外注入响应字段（captchaUrl/notificationUrl）
	authCalls    int32
	loginCalls   int32 // /pass/serviceLogin 调用数
	locationHits int32
	clientSign   string // 收到的 clientSign 参数
	hash         string // 收到的 hash 参数
	sid          string // 收到的 sid 参数
	lastCookie   string // /pass/location 收到的 cookie
}

func (s *accountStub) handler(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, "/pass/serviceLogin") &&
		r.URL.Query().Get("sid") == SIDAccount:
		atomic.AddInt32(&s.loginCalls, 1)
		w.Header().Add("Set-Cookie", "deviceId=stub-device; Path=/; Domain=.xiaomi.com")
		// 带 passToken 的请求（续期/换取令牌）返回已认证形态（含 location）
		if strings.Contains(r.Header.Get("Cookie"), "passToken=") {
			fmt.Fprint(w, `&&&START&&&{"code":0,"location":"`+stubBase(r)+`/pass/location","ssecurity":"sec",`+
				`"nonce":18446744073709551616,"userId":123,"cUserId":"123"}`)
			return
		}
		fmt.Fprint(w, `&&&START&&&{"code":0,"_sign":"SIGN1","qs":"QSVAL","callback":"https://account.xiaomi.com/stub/cb"}`)

	case strings.HasPrefix(r.URL.Path, "/pass/serviceLogin") &&
		r.URL.Query().Get("sid") == SIDQR:
		w.Header().Add("Set-Cookie", "deviceId=stub-device")
		fmt.Fprint(w, `&&&START&&&{"code":0,"_sign":"QR_SIGN","qs":"QR_QS","callback":"https://account.xiaomi.com/stub/cb"}`)

	case r.URL.Path == "/pass/serviceLoginAuth2":
		atomic.AddInt32(&s.authCalls, 1)
		r.ParseForm()
		s.mu.Lock()
		s.hash = r.FormValue("hash")
		s.sid = r.FormValue("sid")
		s.mu.Unlock()
		if s.authCode != 0 {
			fmt.Fprintf(w, `&&&START&&&{"code":%d,"description":"stub err"}`, s.authCode)
			return
		}
		if s.extraAuth != "" {
			fmt.Fprintf(w, `&&&START&&&{"code":0,%s}`, s.extraAuth)
			return
		}
		fmt.Fprint(w, `&&&START&&&{"code":0,"location":"`+stubBase(r)+`/pass/location","ssecurity":"sec",`+
			`"nonce":18446744073709551616,"userId":123,"cUserId":"123"}`)

	case r.URL.Path == "/pass/location":
		atomic.AddInt32(&s.locationHits, 1)
		s.mu.Lock()
		s.clientSign = r.URL.Query().Get("clientSign")
		s.lastCookie = r.Header.Get("Cookie")
		s.mu.Unlock()
		// 密码登录链上补齐身份 cookie；passToken 换取分支不回写
		// passToken/userId（真实行为：凭据不变，仅签发 serviceToken）
		if !strings.Contains(r.Header.Get("Cookie"), "passToken=") {
			w.Header().Add("Set-Cookie", "serviceToken=STK; Path=/; Domain=.xiaomi.com")
			w.Header().Add("Set-Cookie", "userId=123; Path=/; Domain=.xiaomi.com")
			w.Header().Add("Set-Cookie", "passToken=PT; Path=/; Domain=.xiaomi.com")
		} else {
			w.Header().Add("Set-Cookie", "serviceToken=STK; Path=/; Domain=.xiaomi.com")
		}
		w.Header().Set("Location", stubBase(r)+"/pass/final")
		w.WriteHeader(302)

	case r.URL.Path == "/pass/final":
		fmt.Fprint(w, "ok")

	default:
		http.NotFound(w, r)
	}
}

func stubBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// newStubEngine 起桩服务并返回指向它的引擎（Now 固定为 1000000000000）。
func newStubEngine(t *testing.T, mutate func(*accountStub), opts ...func(*Engine)) (*Engine, *accountStub) {
	t.Helper()
	stub := &accountStub{}
	if mutate != nil {
		mutate(stub)
	}
	srv := httptest.NewServer(http.HandlerFunc(stub.handler))
	t.Cleanup(srv.Close)
	// 默认项在前、调用方覆写在后
	opts = append([]func(*Engine){
		func(e *Engine) {
			e.AccountBase = srv.URL
			e.APIBase = srv.URL
			e.Username = "user@example.com"
			e.Password = "p@ss"
			e.Now = func() int64 { return 1_000_000_000_000 }
			e.Sleep = func(time.Duration) {}
		},
	}, opts...)
	e, err := NewEngine(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return e, stub
}

// TestLoginWithPasswordGolden 三步密码登录全流程 + 黄金向量断言。
func TestLoginWithPasswordGolden(t *testing.T) {
	e, stub := newStubEngine(t, nil)
	if err := e.LoginWithPassword(); err != nil {
		t.Fatalf("LoginWithPassword: %v", err)
	}
	if got := atomic.LoadInt32(&stub.authCalls); got != 1 {
		t.Fatalf("serviceLoginAuth2 调用 %d 次", got)
	}
	// MD5(密码) 大写 hex 黄金断言
	if stub.hash != goldMD5 {
		t.Errorf("hash = %q, want %q", stub.hash, goldMD5)
	}
	if stub.sid != SIDAccount {
		t.Errorf("sid = %q", stub.sid)
	}
	// clientSign 黄金断言（nonce 从原文正则抓取的 64 位大整数；
	// Query().Get 已做 URL 解码）
	if stub.clientSign != goldSignBig {
		t.Errorf("clientSign = %q, want %q", stub.clientSign, goldSignBig)
	}
	// 重定向链带上了 deviceId（会话种子）
	if !strings.Contains(stub.lastCookie, "deviceId=") {
		t.Errorf("最终 cookie 缺 deviceId: %q", stub.lastCookie)
	}
	// 会话落盘
	s := e.Session()
	if s == nil || s.ServiceToken != "STK" || s.PassToken != "PT" ||
		s.Ssecurity != "sec" || s.UserID != "123" || s.CUserID != "123" {
		t.Errorf("会话不匹配: %+v", s)
	}
	if s.DeviceSeed == "" {
		t.Error("会话缺 deviceSeed")
	}
}

// TestLoginWrongPassword 密码错误→中文原因。
func TestLoginWrongPassword(t *testing.T) {
	e, _ := newStubEngine(t, func(s *accountStub) { s.authCode = 70016 })
	err := e.LoginWithPassword()
	if err == nil || !strings.Contains(err.Error(), "账号或密码错误") {
		t.Errorf("err = %v", err)
	}
}

// TestLoginNeedCaptcha 需要图形验证码→结构化错误。
func TestLoginNeedCaptcha(t *testing.T) {
	e, _ := newStubEngine(t, func(s *accountStub) {
		s.extraAuth = `"captchaUrl":"https://account.xiaomi.com/captcha"`
	})
	err := e.LoginWithPassword()
	ce, ok := err.(*ErrNeedCaptcha)
	if !ok {
		t.Fatalf("want ErrNeedCaptcha, got %v", err)
	}
	if ce.ImageB64 == "" {
		t.Error("应带验证码图 base64")
	}
}

// TestLoginNeedVerify 需要二次验证→结构化错误。
func TestLoginNeedVerify(t *testing.T) {
	e, _ := newStubEngine(t, func(s *accountStub) {
		s.extraAuth = `"notificationUrl":"https://account.xiaomi.com/verify"`
	})
	err := e.LoginWithPassword()
	ve, ok := err.(*ErrNeedVerify)
	if !ok {
		t.Fatalf("want ErrNeedVerify, got %v", err)
	}
	if ve.NotificationURL == "" || ve.Account != "user@example.com" {
		t.Errorf("verify err = %+v", ve)
	}
}

// TestRefreshWithPassToken 过期 token 用 passToken 温和续期。
func TestRefreshWithPassToken(t *testing.T) {
	e, stub := newStubEngine(t, nil)
	dir := t.TempDir()
	e.store = NewSessionStore(dir)
	e.saveSession(&Session{UserID: "123", PassToken: "PT", ServiceToken: "old",
		ObtainedAt: e.Now() - TokenLifetimeMs, DeviceSeed: "seed"})
	if !e.RefreshWithPassToken(e.Session()) {
		t.Fatal("RefreshWithPassToken 应成功")
	}
	s := e.Session()
	if s.ServiceToken != "STK" {
		t.Errorf("token = %q", s.ServiceToken)
	}
	if s.ObtainedAt != e.Now() {
		t.Errorf("ObtainedAt 未刷新: %d", s.ObtainedAt)
	}
	if atomic.LoadInt32(&stub.authCalls) != 0 {
		t.Error("续期不应提交密码登录")
	}
}

// TestEnsureTokenReloginRequired 纯扫码账号过期→结构化错误。
func TestEnsureTokenReloginRequired(t *testing.T) {
	e, _ := newStubEngine(t, nil, func(e *Engine) {
		e.Username = ""
		e.Password = ""
	})
	err := e.EnsureToken()
	if err != ErrReloginRequired {
		t.Errorf("want ErrReloginRequired, got %v", err)
	}
}

// TestEnsureTokenSingleflight 并发 EnsureToken 只触发一次刷新。
func TestEnsureTokenSingleflight(t *testing.T) {
	e, stub := newStubEngine(t, nil)
	e.saveSession(&Session{UserID: "123", PassToken: "PT", ServiceToken: "old",
		ObtainedAt: e.Now() - TokenLifetimeMs, DeviceSeed: "seed"})
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.EnsureToken(); err != nil {
				t.Errorf("EnsureToken: %v", err)
			}
		}()
	}
	wg.Wait()
	if calls := atomic.LoadInt32(&stub.loginCalls); calls != 1 {
		t.Errorf("serviceLogin 被调用 %d 次（want 1，刷新应合并）", calls)
	}
}

// ---- 扫码登录 ----

// qrStub 在账号桩之上加 longPolling 端点。
type qrStub struct {
	*accountStub
	pollCalls int32
	withUser  bool
}

func newQRStubEngine(t *testing.T, withUser bool) (*Engine, *qrStub) {
	t.Helper()
	q := &qrStub{accountStub: &accountStub{}, withUser: withUser}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/longPolling/loginUrl" {
			fmt.Fprint(w, `&&&START&&&{"code":0,"qr":"`+stubBase(r)+`/qr.png","loginUrl":"https://mi.com/qrpage","lp":"`+stubBase(r)+`/longPolling/poll","timeout":120}`)
			return
		}
		if r.URL.Path == "/qr.png" {
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("PNGDATA"))
			return
		}
		if r.URL.Path == "/longPolling/poll" {
			atomic.AddInt32(&q.pollCalls, 1)
			if q.withUser {
				fmt.Fprint(w, `{"code":0,"passToken":"QR_PT","userId":"777","cUserId":"777"}`)
			} else {
				fmt.Fprint(w, `{"code":0}`)
			}
			return
		}
		q.handler(w, r)
	}))
	t.Cleanup(srv.Close)
	e, err := NewEngine(func(e *Engine) {
		e.AccountBase = srv.URL
		e.APIBase = srv.URL
		e.Now = func() int64 { return 1_000_000_000_000 }
	})
	if err != nil {
		t.Fatal(err)
	}
	return e, q
}

// TestQRStartAndPoll 扫码：起二维码→等待→手机确认→换 token 落盘。
func TestQRStartAndPoll(t *testing.T) {
	e, q := newQRStubEngine(t, false)
	start, err := e.StartQRLogin()
	if err != nil {
		t.Fatal(err)
	}
	if start.LoginURL == "" || start.ExpiresInSec != 120 {
		t.Errorf("start = %+v", start)
	}
	if !strings.HasPrefix(start.QRImage, "data:image/png;base64,") {
		t.Errorf("QRImage = %q", start.QRImage)
	}
	if st := e.PollQRLogin(); st.State != QRWaiting {
		t.Errorf("第一轮应 waiting，got %+v", st)
	}
	// 手机确认了
	q.withUser = true
	if st := e.PollQRLogin(); st.State != QRDone {
		t.Fatalf("确认后应 done，got %+v", st)
	}
	s := e.Session()
	if s == nil || s.ServiceToken != "STK" || s.PassToken != "QR_PT" || s.UserID != "777" {
		t.Errorf("扫码会话 = %+v", s)
	}
	// 再轮询：pendingQR 已清 → expired
	if st := e.PollQRLogin(); st.State != QRExpired {
		t.Errorf("完成后应 expired，got %+v", st)
	}
}

// TestQRExpired 超时→expired。
func TestQRExpired(t *testing.T) {
	e, _ := newQRStubEngine(t, false)
	if _, err := e.StartQRLogin(); err != nil {
		t.Fatal(err)
	}
	e.Now = func() int64 { return 1_000_000_000_000 + 121_000 }
	if st := e.PollQRLogin(); st.State != QRExpired {
		t.Errorf("got %+v", st)
	}
}

// TestQRNoPending 没起过扫码→expired 提示刷新。
func TestQRNoPending(t *testing.T) {
	e, _ := newQRStubEngine(t, false)
	if st := e.PollQRLogin(); st.State != QRExpired {
		t.Errorf("got %+v", st)
	}
}
