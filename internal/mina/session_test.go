package mina

import (
	"os"
	"strings"
	"testing"
	"time"
)

// TestClientSignGolden 锁定 clientSign 算法（sha1("nonce=<n>&<ssecurity>")
// 的 base64）——外部 python 预计算的黄金值，防止移植走样。
func TestClientSignGolden(t *testing.T) {
	cases := []struct{ nonce, sec, want string }{
		{"1234567890", "sec", "vMRRnBfmA4gZNFNK/pz0ZbyMcCk="},
		{"18446744073709551616", "s3cr3t!", "LvqogR6aE4LK/HFaInnFHYl3xgQ="},
		{"18446744073709551616", "sec", "JLi8Elnb9Y4D/0ZDYkUOof2PioA="},
	}
	for _, c := range cases {
		if got := ClientSign(c.nonce, c.sec); got != c.want {
			t.Errorf("ClientSign(%q,%q) = %q, want %q", c.nonce, c.sec, got, c.want)
		}
	}
}

// TestExtractBigNonce nonce 是超过 2^53 的大整数，必须从原文抓。
func TestExtractBigNonce(t *testing.T) {
	raw := `&&&START&&&{"ssecurity":"abc","nonce":18446744073709551616,"code":0}`
	if got := ExtractBigNonce(raw); got != "18446744073709551616" {
		t.Errorf("ExtractBigNonce = %q", got)
	}
	if got := ExtractBigNonce(`{"code":0}`); got != "" {
		t.Errorf("缺 nonce 应返回空串，got %q", got)
	}
}

// TestStripPrefix 验证 &&&START&&& 前缀剥离。
func TestStripPrefix(t *testing.T) {
	if got := stripXiaomiPrefix("&&&START&&&{\"code\":0}"); got != `{"code":0}` {
		t.Errorf("stripXiaomiPrefix = %q", got)
	}
}

// TestRequestIDFormat requestId 必须是 app_ios_<30 位小写字母数字>。
func TestRequestIDFormat(t *testing.T) {
	id := NewRequestID()
	if len(id) != len("app_ios_")+30 {
		t.Fatalf("len(%q) = %d", id, len(id))
	}
	if !strings.HasPrefix(id, "app_ios_") {
		t.Fatalf("前缀错: %q", id)
	}
	for _, r := range id[len("app_ios_"):] {
		if !strings.ContainsRune(requestIDAlphabet, r) {
			t.Fatalf("非法字符 %q in %q", r, id)
		}
	}
}

// TestUATemplate UA 必须内嵌 deviceId（风控关联设备指纹）。
func TestUATemplate(t *testing.T) {
	ua := UATemplate("deadbeef")
	want := "Android-7.1.1-1.0.0-ONEPLUS A3010-136-deadbeef APP/xiaomi.smarthome APPV/62830"
	if ua != want {
		t.Errorf("UA = %q, want %q", ua, want)
	}
}

// TestSessionRoundTrip 会话落盘/读回 + 文件权限 0600 + 目录 0700。
func TestSessionRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st := NewSessionStore(dir)
	sess := &Session{UserID: "u1", ServiceToken: "tok", Ssecurity: "sec",
		PassToken: "pt", ObtainedAt: 100, DeviceSeed: "seed"}
	if err := st.Save(sess); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(st.Path()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("会话文件权限 = %v（want -rw-------）", fi.Mode())
	}
	got, err := st.Load()
	if err != nil || got == nil {
		t.Fatalf("Load = %v, %v", got, err)
	}
	if got.ServiceToken != "tok" || got.DeviceSeed != "seed" {
		t.Errorf("读回不匹配: %+v", got)
	}
}

// TestSessionCorrupted 损坏文件当没有（走重新登录）。
func TestSessionCorrupted(t *testing.T) {
	dir := t.TempDir()
	st := NewSessionStore(dir)
	os.WriteFile(st.Path(), []byte("{not json"), 0o600)
	got, err := st.Load()
	if err != nil || got != nil {
		t.Errorf("损坏文件应返回 nil,nil，got %v,%v", got, err)
	}
}

// TestMissingFile 不存在返回 nil 无错误。
func TestMissingFile(t *testing.T) {
	got, err := NewSessionStore(t.TempDir()).Load()
	if err != nil || got != nil {
		t.Errorf("got %v,%v", got, err)
	}
}

// TestFresh 12h 有效期 - 2h 余量的边界。
func TestFresh(t *testing.T) {
	now := int64(1_000_000_000_000)
	s := &Session{ServiceToken: "t", ObtainedAt: now}
	if !s.fresh(func() int64 { return now }) {
		t.Error("刚拿到的 token 应 fresh")
	}
	if s.fresh(func() int64 { return now + TokenLifetimeMs - TokenRefreshMarginMs }) {
		t.Error("进入 2h 余量应视为过期")
	}
	var nilS *Session
	if nilS.fresh(func() int64 { return now }) {
		t.Error("nil 会话不 fresh")
	}
}

// TestCookieJar 收集 + 保序渲染。
func TestCookieJar(t *testing.T) {
	jar := NewCookieJar()
	jar.Collect([]string{
		"userId=123; path=/; domain=.xiaomi.com",
		"serviceToken=abc; Secure",
		"deviceId=xyz",
	})
	want := "userId=123; serviceToken=abc; deviceId=xyz"
	if got := jar.Header(); got != want {
		t.Errorf("Cookie 头 = %q, want %q", got, want)
	}
	if jar.Get("serviceToken") != "abc" {
		t.Error("Get 失败")
	}
}

// TestDeviceSeedPersistence 同一引擎复用 seed，换引擎（重启）从会话文件读回。
func TestDeviceSeedPersistence(t *testing.T) {
	dir := t.TempDir()
	e1, err := NewEngine(func(e *Engine) { e.DataDir = dir })
	if err != nil {
		t.Fatal(err)
	}
	seed1 := e1.DeviceSeed()
	if seed1 != e1.DeviceSeed() {
		t.Error("同一引擎两次取值应一致")
	}
	e2, err := NewEngine(func(e *Engine) { e.DataDir = dir })
	if err != nil {
		t.Fatal(err)
	}
	if got := e2.DeviceSeed(); got != seed1 {
		t.Errorf("重启后 seed = %q, want %q（换设备可能触发风控）", got, seed1)
	}
}

// TestNowIsWallClock 默认时钟走真实时间。
func TestNowIsWallClock(t *testing.T) {
	e, err := NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	diff := e.Now() - time.Now().UnixMilli()
	if diff < -5000 || diff > 5000 {
		t.Errorf("默认时钟偏移 %dms", diff)
	}
}
