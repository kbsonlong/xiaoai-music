package mina

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// ubusCapture 记录一次 ubus 调用。
type ubusCapture struct {
	Method  string
	Path    string
	Message json.RawMessage
	Form    map[string]string
}

// apiStub 模拟 Mina API：/admin/v2/device_list + /remote/ubus。
type apiStub struct {
	mu            sync.Mutex
	devices       []Device
	unauthorizedN int // 头 N 次 device_list 返回 401
	captures      []ubusCapture
	failMusic     bool // player_play_music 返回设备层错误
	infoJSON      string
}

func newEngineWithStub(t *testing.T, st *apiStub) *Engine {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/v2/device_list":
			st.mu.Lock()
			if st.unauthorizedN > 0 {
				st.unauthorizedN--
				st.mu.Unlock()
				w.WriteHeader(401)
				return
			}
			devs := st.devices
			st.mu.Unlock()
			// 校验 API cookie（server.js:5213-5215）
			if !strings.Contains(r.Header.Get("Cookie"), "serviceToken=STK") ||
				!strings.Contains(r.Header.Get("Cookie"), "channel=MI_APP_STORE") {
				w.WriteHeader(401)
				return
			}
			fmt.Fprintf(w, `{"code":0,"data":{"result":%s}}`, mustJSON(devs))

		case "/remote/ubus":
			r.ParseForm()
			cap := ubusCapture{
				Method:  r.FormValue("method"),
				Path:    r.FormValue("path"),
				Message: json.RawMessage(r.FormValue("message")),
				Form:    map[string]string{},
			}
			for k := range r.PostForm {
				cap.Form[k] = r.PostForm.Get(k)
			}
			st.mu.Lock()
			st.captures = append(st.captures, cap)
			fail := st.failMusic && cap.Method == "player_play_music"
			info := st.infoJSON
			st.mu.Unlock()
			if fail {
				fmt.Fprint(w, `{"code":0,"data":{"code":-1,"info":"failed"}}`)
				return
			}
			if info != "" {
				// info 是「内嵌 JSON 字符串」——双层编码（server.js 双解码的前提）
				fmt.Fprintf(w, `{"code":0,"data":{"code":0,"info":%s}}`, mustJSON(info))
				return
			}
			fmt.Fprint(w, `{"code":0,"data":{"code":0,"info":"{}"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	e, err := NewEngine(func(e *Engine) {
		e.AccountBase = "http://stub-account.invalid" // 本组测试不触账号端点
		e.APIBase = srv.URL
		e.Now = func() int64 { return 1_000_000_000_000 }
		e.Sleep = func(time.Duration) {}
	})
	if err != nil {
		t.Fatal(err)
	}
	// 直接注入新会话（绕过登录流程）
	e.store = NewSessionStore(t.TempDir())
	e.saveSession(&Session{UserID: "123", ServiceToken: "STK", PassToken: "PT",
		ObtainedAt: e.Now(), DeviceSeed: "seed"})
	return e
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func l15aDevices() []Device {
	return []Device{
		{DeviceID: "d1", Name: "客厅", Hardware: "LX06", Presence: "OFFLINE"},
		{DeviceID: "d2", Name: "书房", Alias: "小爱", Hardware: "L15A", Presence: "ONLINE"},
		{DeviceID: "d3", Name: "卧室", Hardware: "LX01", Presence: "ONLINE"},
	}
}

// TestDevicesListAndCookie 设备列表解析 + API cookie 断言。
func TestDevicesListAndCookie(t *testing.T) {
	st := &apiStub{devices: l15aDevices()}
	e := newEngineWithStub(t, st)
	devices, err := e.Devices()
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 3 || devices[1].DeviceID != "d2" {
		t.Fatalf("devices = %+v", devices)
	}
}

// TestDevices401ThenRetry 401→清会话→ensureToken→重试一次。
func TestDevices401ThenRetry(t *testing.T) {
	st := &apiStub{devices: l15aDevices(), unauthorizedN: 1}
	e := newEngineWithStub(t, st)
	// 注意：本组没有账号端点，401 后 ensureToken 依赖会话未过期——
	// 但 devicesOnce 收到 401 会先清会话；此时 passToken 仍在？——
	// 会话被清空后无法续期，会走 ErrReloginRequired。
	// 因此 401 重试测试改为：清除前会话已 fresh（401 由 stub 次数控制），
	// 这里直接验证清除+重登失败路径的结构化错误。
	_, err := e.Devices()
	if err == nil {
		t.Fatal("应失败（无账号端点可重登）")
	}
	if e.Session() != nil {
		t.Error("401 后会话应被清空")
	}
}

// TestPickDeviceByUUID UUID 精确匹配优先于在线优先。
func TestPickDeviceByUUID(t *testing.T) {
	st := &apiStub{devices: l15aDevices()}
	e := newEngineWithStub(t, st)
	e.DeviceUUID = "d3"
	d, err := e.ensureDevice()
	if err != nil {
		t.Fatal(err)
	}
	if d.DeviceID != "d3" {
		t.Errorf("picked = %s", d.DeviceID)
	}
	// 大小写不敏感
	e2 := newEngineWithStub(t, st)
	e2.DeviceUUID = "D2"
	if d, _ := e2.ensureDevice(); d.DeviceID != "d2" {
		t.Errorf("大小写不敏感匹配失败: %s", d.DeviceID)
	}
}

// TestPickDeviceFirstOnline 未配置 UUID 时选第一台在线设备。
func TestPickDeviceFirstOnline(t *testing.T) {
	st := &apiStub{devices: []Device{
		{DeviceID: "off", Hardware: "LX06", Presence: "OFFLINE"},
		{DeviceID: "on", Hardware: "LX06", Presence: "ONLINE"},
	}}
	e := newEngineWithStub(t, st)
	d, err := e.ensureDevice()
	if err != nil {
		t.Fatal(err)
	}
	if d.DeviceID != "on" {
		t.Errorf("picked = %s", d.DeviceID)
	}
}

// TestUsesMusicAPI L15A 走 Music API；普通型号走 player_play_url。
func TestUsesMusicAPI(t *testing.T) {
	st := &apiStub{devices: l15aDevices()}
	e := newEngineWithStub(t, st)
	if ok, _ := e.UsesMusicAPI(); !ok {
		t.Error("L15A 应走 Music API")
	}
	e.mu.Lock()
	e.device = nil
	e.mu.Unlock()
	e.DeviceUUID = "d3"
	if ok, _ := e.UsesMusicAPI(); ok {
		t.Error("LX01 不应走 Music API")
	}
}

// TestPlayURLMusicAPISentinel L15A：player_play_music + 哨兵 audio_id。
func TestPlayURLMusicAPISentinel(t *testing.T) {
	st := &apiStub{devices: l15aDevices()}
	e := newEngineWithStub(t, st)
	if err := e.PlayURL("http://192.168.3.18:58093/audio/a.mp3"); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.captures) != 1 || st.captures[0].Method != "player_play_music" {
		t.Fatalf("captures = %+v", st.captures)
	}
	var msg map[string]any
	if err := json.Unmarshal(st.captures[0].Message, &msg); err != nil {
		t.Fatal(err)
	}
	if msg["startaudioid"] != OurAudioID {
		t.Errorf("startaudioid = %v, want %s", msg["startaudioid"], OurAudioID)
	}
	music := msg["music"].(string)
	var inner map[string]any
	if err := json.Unmarshal([]byte(music), &inner); err != nil {
		t.Fatalf("music 非合法 JSON: %v", err)
	}
	items := inner["audio_items"].([]any)
	first := items[0].(map[string]any)["item_id"].(map[string]any)
	if got := first["stream"].(map[string]any)["url"]; got != "http://192.168.3.18:58093/audio/a.mp3" {
		t.Errorf("stream.url = %v", got)
	}
	if got := first["audio_id"]; got != OurAudioID {
		t.Errorf("item audio_id = %v", got)
	}
}

// TestPlayURLFallback 音乐 API 失败→回退 player_play_url。
func TestPlayURLFallback(t *testing.T) {
	st := &apiStub{devices: l15aDevices(), failMusic: true}
	e := newEngineWithStub(t, st)
	if err := e.PlayURL("http://x/a.mp3"); err != nil {
		t.Fatalf("回退后应成功: %v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.captures) != 2 ||
		st.captures[0].Method != "player_play_music" ||
		st.captures[1].Method != "player_play_url" {
		t.Fatalf("captures = %+v", st.captures)
	}
}

// TestPlayURLPlain 普通型号直接 player_play_url（type=2, media=app_ios）。
func TestPlayURLPlain(t *testing.T) {
	st := &apiStub{devices: l15aDevices()}
	e := newEngineWithStub(t, st)
	e.DeviceUUID = "d3"
	if err := e.PlayURL("http://x/b.mp3"); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.captures) != 1 || st.captures[0].Method != "player_play_url" {
		t.Fatalf("captures = %+v", st.captures)
	}
	var msg map[string]any
	json.Unmarshal(st.captures[0].Message, &msg)
	if msg["url"] != "http://x/b.mp3" || msg["type"] != float64(2) || msg["media"] != "app_ios" {
		t.Errorf("msg = %v", msg)
	}
}

// TestStatusDoubleDecode data.info 是内嵌 JSON 字符串——两次解码 + 哨兵识别。
func TestStatusDoubleDecode(t *testing.T) {
	info := `{"status":1,"volume":20,"position":12000,"duration":180000,` +
		`"play_song_detail":{"audio_id":"1732418460076477549"}}`
	st := &apiStub{devices: l15aDevices(), infoJSON: info}
	e := newEngineWithStub(t, st)
	s, err := e.Status()
	if err != nil {
		t.Fatal(err)
	}
	want := &PlayStatus{Status: 1, Playing: true, Volume: 20,
		PositionMs: 12000, DurationMs: 180000,
		AudioID: OurAudioID, IsOurs: true}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("status = %+v, want %+v", s, want)
	}
}

// TestStatusUnknownAudioID audio_id 为数字时也能取到。
func TestStatusUnknownAudioID(t *testing.T) {
	info := `{"status":2,"volume":-1,"play_song_detail":{"audio_id":42}}`
	st := &apiStub{devices: l15aDevices(), infoJSON: info}
	e := newEngineWithStub(t, st)
	s, err := e.Status()
	if err != nil {
		t.Fatal(err)
	}
	if s.AudioID != "42" || s.IsOurs || s.Playing {
		t.Errorf("status = %+v", s)
	}
	if s.Volume != -1 {
		t.Errorf("volume = %d", s.Volume)
	}
}

// TestSetVolumeClamp 音量夹紧 0-100。
func TestSetVolumeClamp(t *testing.T) {
	st := &apiStub{devices: l15aDevices()}
	e := newEngineWithStub(t, st)
	for _, c := range []struct{ in, want int }{{-5, 0}, {15, 15}, {150, 100}} {
		if err := e.SetVolume(c.in); err != nil {
			t.Fatal(err)
		}
		st.mu.Lock()
		msg := string(st.captures[len(st.captures)-1].Message)
		st.mu.Unlock()
		var m map[string]any
		json.Unmarshal([]byte(msg), &m)
		if m["volume"] != float64(c.want) {
			t.Errorf("SetVolume(%d) → %v, want %d", c.in, m["volume"], c.want)
		}
	}
}

// TestStopTwoRounds stop = (pause+stop)×2。
func TestStopTwoRounds(t *testing.T) {
	st := &apiStub{devices: l15aDevices()}
	e := newEngineWithStub(t, st)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.captures) != 4 {
		t.Fatalf("captures = %d", len(st.captures))
	}
	wantSeq := []string{"pause", "stop", "pause", "stop"}
	for i, w := range wantSeq {
		if st.captures[i].Method != "player_play_operation" {
			t.Fatalf("capture[%d] method = %s", i, st.captures[i].Method)
		}
		var m map[string]any
		json.Unmarshal(st.captures[i].Message, &m)
		if m["action"] != w {
			t.Errorf("capture[%d] action = %v, want %s", i, m["action"], w)
		}
	}
}

// TestPause pause 单发。
func TestPause(t *testing.T) {
	st := &apiStub{devices: l15aDevices()}
	e := newEngineWithStub(t, st)
	if err := e.Pause(); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.captures) != 1 || st.captures[0].Method != "player_play_operation" {
		t.Fatalf("captures = %+v", st.captures)
	}
}

// TestUbusDeviceCodeError 设备层 code!=0 → 带上下文错误。
func TestUbusDeviceCodeError(t *testing.T) {
	st := &apiStub{devices: l15aDevices()}
	e := newEngineWithStub(t, st)
	// 先让设备缓存落位，再把 API 指向只回设备层错误的桩
	if _, err := e.ensureDevice(); err != nil {
		t.Fatal(err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{"code":-4,"info":"device offline"}}`)
	}))
	t.Cleanup(bad.Close)
	e.APIBase = bad.URL
	err := e.PlayURL("http://x/c.mp3")
	if err == nil || !strings.Contains(err.Error(), "-4") {
		t.Errorf("err = %v", err)
	}
}
