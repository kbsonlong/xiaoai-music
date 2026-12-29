package mina

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Engine 是小爱音箱直连引擎：会话管理 + 设备发现 + ubus 控制。
// 零第三方依赖；所有端点字段可覆写供 httptest 桩测试。
type Engine struct {
	// AccountBase / APIBase 是小米服务根地址（测试可指到本地桩）。
	AccountBase string
	APIBase     string
	// DataDir 存 mina-session.json（0600）。
	DataDir string
	// DeviceUUID 是目标音箱（空=自动选第一台在线设备）。
	DeviceUUID string
	// Username / Password 为空时仅支持扫码登录。
	Username string
	Password string
	// QRLoginOnly 表示账号是纯扫码登录（无密码），token 失效只能重扫。
	QRLoginOnly bool
	// HTTP 可注入自定义客户端（必须关闭自动重定向跟随）。
	HTTP *http.Client
	// Now / Sleep 可注入（测试固定时钟、跳过 600ms 停顿）。
	Now   func() int64
	Sleep func(time.Duration)

	mu        sync.Mutex
	selectMu  sync.Mutex
	session   *Session
	device    *Device
	store     *SessionStore
	pendingQR *pendingQR

	// refreshMu 串行化 token 刷新（防并发重复登录/风控，singleflight 语义）。
	refreshMu   sync.Mutex
	refreshing  bool
	refreshDone chan struct{}
	refreshErr  error
}

// NewEngine 构造引擎并加载已有会话。
func NewEngine(opts ...func(*Engine)) (*Engine, error) {
	e := &Engine{
		AccountBase: "https://account.xiaomi.com",
		APIBase:     "https://api2.mina.mi.com",
		Now:         func() int64 { return time.Now().UnixMilli() },
		Sleep:       time.Sleep,
	}
	for _, o := range opts {
		o(e)
	}
	if e.HTTP == nil {
		e.HTTP = &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse // 手动跟随以收每一跳 cookie
			},
		}
	}
	e.store = NewSessionStore(e.DataDir)
	sess, err := e.store.Load()
	if err != nil {
		return nil, err
	}
	e.session = sess
	if e.DeviceUUID == "" {
		if err := e.loadSelectedDevice(); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// saveSession 原子保存会话（内存 + 文件）。
func (e *Engine) saveSession(s *Session) {
	e.mu.Lock()
	e.session = s
	e.mu.Unlock()
	_ = e.store.Save(s) // 写失败下轮自动重登
}

// Session 返回当前会话快照（可为 nil）。
func (e *Engine) Session() *Session {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.session
}

// SessionFresh 判断当前会话是否具有仍在有效期内的 serviceToken。
func (e *Engine) SessionFresh() bool {
	e.mu.Lock()
	s := e.session
	e.mu.Unlock()
	return s.fresh(e.Now)
}

type selectedDeviceFile struct {
	DeviceID string `json:"deviceId"`
}

func (e *Engine) selectedDevicePath() string {
	return filepath.Join(e.DataDir, "selected-device.json")
}

func (e *Engine) loadSelectedDevice() error {
	if e.DataDir == "" {
		return nil
	}
	b, err := os.ReadFile(e.selectedDevicePath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("mina: 读取目标设备设置: %w", err)
	}
	var saved selectedDeviceFile
	if err := json.Unmarshal(b, &saved); err != nil {
		return fmt.Errorf("mina: 解析目标设备设置: %w", err)
	}
	e.DeviceUUID = strings.TrimSpace(saved.DeviceID)
	return nil
}

// SelectedDevice 返回当前已缓存目标音箱的副本。
func (e *Engine) SelectedDevice() *Device {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.device == nil {
		return nil
	}
	device := *e.device
	return &device
}

// SetSelectedDevice 设置并持久化当前目标音箱。
func (e *Engine) SetSelectedDevice(device Device) error {
	device.DeviceID = strings.TrimSpace(device.DeviceID)
	if device.DeviceID == "" {
		return errors.New("mina: 设备 ID 不能为空")
	}
	e.selectMu.Lock()
	defer e.selectMu.Unlock()
	if e.DataDir != "" {
		if err := os.MkdirAll(e.DataDir, 0700); err != nil {
			return fmt.Errorf("mina: 创建设备设置目录: %w", err)
		}
		b, err := json.Marshal(selectedDeviceFile{DeviceID: device.DeviceID})
		if err != nil {
			return err
		}
		path := e.selectedDevicePath()
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, b, 0600); err != nil {
			return fmt.Errorf("mina: 保存目标设备设置: %w", err)
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("mina: 保存目标设备设置: %w", err)
		}
	}
	e.mu.Lock()
	e.DeviceUUID = device.DeviceID
	selected := device
	e.device = &selected
	e.mu.Unlock()
	return nil
}

// SelectDevice 从账号设备列表中校验并选择指定设备。
func (e *Engine) SelectDevice(deviceID string) (*Device, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return nil, errors.New("mina: 设备 ID 不能为空")
	}
	devices, err := e.Devices()
	if err != nil {
		return nil, err
	}
	for i := range devices {
		if strings.EqualFold(devices[i].DeviceID, deviceID) {
			if err := e.SetSelectedDevice(devices[i]); err != nil {
				return nil, err
			}
			selected := devices[i]
			return &selected, nil
		}
	}
	return nil, errors.New("mina: 找不到指定设备")
}

// deviceUA 返回带设备指纹的 UA（server.js:4528-4530）。
func (e *Engine) deviceUA() string { return UATemplate(e.DeviceSeed()) }

// DeviceSeed 返回（必要时生成并持久化）登录设备 ID。
// 同一台宿主机必须复用同一 seed，换设备可能触发风控。
func (e *Engine) DeviceSeed() string {
	e.mu.Lock()
	s := e.session
	e.mu.Unlock()
	if s != nil && s.DeviceSeed != "" {
		return s.DeviceSeed
	}
	seed := NewDeviceID()
	e.mu.Lock()
	if e.session == nil {
		e.session = &Session{}
	}
	e.session.DeviceSeed = seed
	sess := e.session
	e.mu.Unlock()
	_ = e.store.Save(sess)
	return seed
}

// EnsureToken 保证 serviceToken 可用：新鲜的直接用；过期的先 passToken
// 续期（温和），失败且配了密码则密码重登；纯扫码账号报 ErrReloginRequired。
// 并发调用合并为一次刷新（server.js:5190-5210 ensureToken 语义）。
func (e *Engine) EnsureToken() error {
	e.refreshMu.Lock()
	if e.refreshing { // 等在途刷新
		done := e.refreshDone
		e.refreshMu.Unlock()
		<-done
		if e.refreshErr != nil {
			return e.refreshErr
		}
		return nil
	}
	e.refreshing = true
	e.refreshDone = make(chan struct{})
	e.refreshMu.Unlock()

	err := e.ensureTokenLocked()

	e.refreshMu.Lock()
	e.refreshErr = err
	e.refreshing = false
	close(e.refreshDone)
	e.refreshMu.Unlock()
	return err
}

func (e *Engine) ensureTokenLocked() error {
	if s := e.Session(); s.fresh(e.Now) {
		return nil
	}
	// passToken 续期
	if s := e.Session(); s != nil && s.PassToken != "" && e.RefreshWithPassToken(s) {
		return nil
	}
	if e.QRLoginOnly || (e.Username == "" && e.Password == "") {
		return ErrReloginRequired
	}
	return e.LoginWithPassword()
}

// apiCookie 是 Mina API 的 cookie 头（server.js:5213-5215）。
func (e *Engine) apiCookie() (string, error) {
	s := e.Session()
	if s == nil || s.ServiceToken == "" {
		return "", ErrReloginRequired
	}
	return fmt.Sprintf("userId=%s; serviceToken=%s; channel=MI_APP_STORE", s.UserID, s.ServiceToken), nil
}

// Device 是设备列表里的一台音箱（server.js:5249-5267 _devices）。
type Device struct {
	DeviceID string `json:"deviceID"`
	Name     string `json:"name"`
	Alias    string `json:"alias"`
	Model    string `json:"model"`
	Hardware string `json:"hardware"`
	MiotDID  string `json:"miotDID"`
	Presence string `json:"presence"` // ONLINE / OFFLINE
	IP       string `json:"ip"`
	MAC      string `json:"mac"`
}

// Online 判断设备是否在线。
func (d *Device) Online() bool { return d.Presence == "ONLINE" }

// DisplayName 返回给用户看的名字：alias > name。
func (d *Device) DisplayName() string {
	if d.Alias != "" {
		return d.Alias
	}
	return d.Name
}

type deviceListResp struct {
	Code int             `json:"code"`
	Data json.RawMessage `json:"data"`
}

// devices 解码 Mina 返回的两种设备列表形态：旧接口将列表放在
// data.result，新接口则直接将列表放在 data。
func (r deviceListResp) devices() ([]Device, error) {
	var devices []Device
	data := bytes.TrimSpace(r.Data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return devices, nil
	}
	if data[0] == '[' {
		if err := json.Unmarshal(data, &devices); err != nil {
			return nil, err
		}
		return devices, nil
	}
	var nested struct {
		Devices []Device `json:"result"`
	}
	if err := json.Unmarshal(data, &nested); err != nil {
		return nil, err
	}
	return nested.Devices, nil
}

// Devices 拉取账号下音箱列表；401 时清会话→ensureToken→重试一次
// （server.js:5220-5278 _devices）。
func (e *Engine) Devices() ([]Device, error) {
	devices, err := e.devicesOnce()
	if err != nil {
		if err == errUnauthorized {
			e.mu.Lock()
			e.session = nil
			e.mu.Unlock()
			if err2 := e.EnsureToken(); err2 != nil {
				return nil, err2
			}
			return e.devicesOnce()
		}
		return nil, err
	}
	return devices, nil
}

var errUnauthorized = fmt.Errorf("mina: 401")

func (e *Engine) devicesOnce() ([]Device, error) {
	cookie, err := e.apiCookie()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet,
		fmt.Sprintf("%s/admin/v2/device_list?master=1&requestId=%s", e.APIBase, NewRequestID()), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", e.deviceUA())
	req.Header.Set("Cookie", cookie)
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 {
		return nil, errUnauthorized
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("mina: 设备列表 HTTP %d", resp.StatusCode)
	}
	var parsed deviceListResp
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	if parsed.Code != 0 {
		return nil, fmt.Errorf("mina: 设备列表失败 code=%d", parsed.Code)
	}
	devices, err := parsed.devices()
	if err != nil {
		return nil, fmt.Errorf("mina: 解析设备列表: %w", err)
	}
	return devices, nil
}

// ensureDevice 选定目标音箱并缓存：config UUID 精确匹配（大小写不敏感）
// > 第一台在线 > 第一台任意（server.js:5286-5303 _pickDevice；参考实现的
// L17A 优先是 jukebox 自身约定，此处改为配置驱动）。
func (e *Engine) ensureDevice() (*Device, error) {
	e.mu.Lock()
	cached := e.device
	deviceUUID := e.DeviceUUID
	e.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	devices, err := e.Devices()
	if err != nil {
		return nil, err
	}
	if len(devices) == 0 {
		return nil, fmt.Errorf("mina: 账号下没有可用音箱")
	}
	var picked *Device
	if deviceUUID != "" {
		for i := range devices {
			if strings.EqualFold(devices[i].DeviceID, deviceUUID) {
				picked = &devices[i]
				break
			}
		}
		if picked == nil {
			return nil, fmt.Errorf("mina: 找不到设备 %s", e.DeviceUUID)
		}
	} else {
		for i := range devices {
			if devices[i].Online() {
				picked = &devices[i]
				break
			}
		}
		if picked == nil {
			picked = &devices[0]
		}
	}
	e.mu.Lock()
	e.device = picked
	e.mu.Unlock()
	return picked, nil
}

// hardwareModelRe 大小写不敏感匹配硬件型号（参考实现同款规则，
// server.js:5310 `new RegExp('^'+model+'$', 'i')`）。
var hardwareModelRe = regexp.MustCompile(`(?i)^L15A$`)

// UsesMusicAPI 判断当前设备是否走 Music API（player_play_music）。
// L15A 必须走 Music API（纯 player_play_url 对它无效，实测结论）。
func (e *Engine) UsesMusicAPI() (bool, error) {
	d, err := e.ensureDevice()
	if err != nil {
		return false, err
	}
	return hardwareModelRe.MatchString(d.Hardware), nil
}

// ubus 调用一次设备控制并校验双层 code（server.js:5312-5336 _ubus）。
// 返回 data 节点；失败带上下文错误。
func (e *Engine) ubus(method, path string, message any) (map[string]any, error) {
	if err := e.EnsureToken(); err != nil {
		return nil, err
	}
	d, err := e.ensureDevice()
	if err != nil {
		return nil, err
	}
	msgBytes, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	form := strings.NewReader(urlValues(map[string]string{
		"deviceId":  d.DeviceID,
		"method":    method,
		"path":      path,
		"message":   string(msgBytes),
		"requestId": NewRequestID(),
	}).Encode())
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/remote/ubus", e.APIBase), form)
	if err != nil {
		return nil, err
	}
	cookie, err := e.apiCookie()
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", e.deviceUA())
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("mina: ubus %s HTTP %d", method, resp.StatusCode)
	}
	var parsed struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	if parsed.Code != 0 {
		return nil, fmt.Errorf("mina: ubus %s 失败 code=%d", method, parsed.Code)
	}
	var data map[string]any
	if err := json.Unmarshal(parsed.Data, &data); err != nil {
		return nil, err
	}
	if intOf(data["code"]) != 0 {
		return nil, fmt.Errorf("mina: ubus %s 设备返回 code=%v", method, data["code"])
	}
	return data, nil
}

// musicTrackNode 是 player_play_music 的单曲 payload
// （server.js:5346-5363 _buildMusicPayload）。cp 元数据可留空，音箱只拉 URL。
type musicTrackNode struct {
	ItemID struct {
		AudioID string `json:"audio_id"`
		CP      struct {
			AlbumID      string `json:"album_id"`
			EpisodeIndex int    `json:"episode_index"`
			ID           string `json:"id"`
			Name         string `json:"name"`
		} `json:"cp"`
		Stream struct {
			URL string `json:"url"`
		} `json:"stream"`
	} `json:"item_id"`
}

// buildMusicPayload 序列化 player_play_music 的 mediaplayer message。
func buildMusicPayload(streamURL string) string {
	track := musicTrackNode{}
	track.ItemID.AudioID = OurAudioID
	track.ItemID.CP = struct {
		AlbumID      string `json:"album_id"`
		EpisodeIndex int    `json:"episode_index"`
		ID           string `json:"id"`
		Name         string `json:"name"`
	}{AlbumID: "-1", EpisodeIndex: 0, ID: "355454500", Name: "xiaowei"}
	track.ItemID.Stream.URL = streamURL
	payload := map[string]any{
		"audio_type": "",
		"audio_items": []any{map[string]any{
			"item_id": track.ItemID,
			"list_params": map[string]any{
				"listId":          "-1",
				"loadmore_offset": 0,
				"origin":          "xiaowei",
				"type":            "MUSIC",
			},
		}},
		"list_params": map[string]any{
			"listId":          "-1",
			"loadmore_offset": 0,
			"origin":          "xiaowei",
			"type":            "MUSIC",
		},
	}
	// music 外层：payload 里 audio_items 与 list_params 同层（server.js:5352-5361）
	music, _ := json.Marshal(payload)
	outer := map[string]any{
		"startaudioid": OurAudioID,
		"music":        string(music),
	}
	b, _ := json.Marshal(outer)
	return string(b)
}

// PlayURL 向当前音箱推流并立刻播放。Music API 设备（L15A 等）走
// player_play_music；其余 player_play_url（server.js:5365-5391 playUrl）。
func (e *Engine) PlayURL(streamURL string) error {
	if err := e.EnsureToken(); err != nil {
		return err
	}
	useMusic, err := e.UsesMusicAPI()
	if err != nil {
		return err
	}
	if useMusic {
		if _, err := e.ubus("player_play_music", "mediaplayer",
			json.RawMessage(buildMusicPayload(streamURL))); err != nil {
			// 失败回退 player_play_url（参考实现同一行为）
			_, ferr := e.ubus("player_play_url", "mediaplayer",
				map[string]any{"url": streamURL, "type": 2, "media": "app_ios"})
			return ferr
		}
		return nil
	}
	_, err = e.ubus("player_play_url", "mediaplayer",
		map[string]any{"url": streamURL, "type": 2, "media": "app_ios"})
	return err
}

// PlayStatus 是播放状态（server.js:5393-5420 status）。
type PlayStatus struct {
	Status     int    // 音箱播放器原始状态码
	Playing    bool   // status==1
	Volume     int    // -1=未知
	AudioID    string // 当前曲目 audio_id（空=未知）
	IsOurs     bool   // AudioID == OurAudioID（我们在播）
	PositionMs int64
	DurationMs int64
}

// Status 查询当前播放状态。data.info 是 JSON 字符串，需两次解码
// （server.js:5393-5420）。
func (e *Engine) Status() (*PlayStatus, error) {
	out, err := e.ubus("player_get_play_status", "mediaplayer",
		map[string]any{})
	if err != nil {
		return nil, err
	}
	infoRaw, _ := out["info"].(string)
	if infoRaw == "" {
		return nil, fmt.Errorf("mina: 播放状态响应缺少 info")
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(infoRaw), &info); err != nil {
		return nil, err
	}
	st := &PlayStatus{Volume: -1}
	if v, ok := info["status"].(float64); ok {
		st.Status = int(v)
		st.Playing = int(v) == 1
	}
	if v, ok := info["volume"].(float64); ok {
		st.Volume = int(v)
	}
	if v, ok := info["position"].(float64); ok {
		st.PositionMs = int64(v)
	}
	if v, ok := info["duration"].(float64); ok {
		st.DurationMs = int64(v)
	}
	if song, ok := info["play_song_detail"].(map[string]any); ok {
		if v, ok := song["audio_id"].(string); ok {
			st.AudioID = v
		} else if v, ok := song["audio_id"].(float64); ok {
			st.AudioID = fmt.Sprintf("%.0f", v)
		}
	}
	st.IsOurs = st.AudioID == OurAudioID
	return st, nil
}

// SetVolume 设置音量，0-100 夹紧（server.js:5422-5427；L15A 是 0-100 刻度）。
func (e *Engine) SetVolume(volume int) error {
	if volume < 0 {
		volume = 0
	}
	if volume > 100 {
		volume = 100
	}
	_, err := e.ubus("player_set_volume", "mediaplayer",
		map[string]any{"volume": volume, "media": "app_ios"})
	return err
}

// Pause 暂停播放。
func (e *Engine) Pause() error {
	return e.playOperation("pause")
}

// Stop 停止播放：pause+stop 连发两轮，间隔 600ms——只 pause 的话部分
// 型号会回到暂停界面仍占用播放器（server.js:5429-5443 stop）。
func (e *Engine) Stop() error {
	for i := 0; i < 2; i++ {
		if err := e.playOperation("pause"); err != nil {
			return err
		}
		if err := e.playOperation("stop"); err != nil {
			return err
		}
		e.Sleep(600 * time.Millisecond)
	}
	return nil
}

func (e *Engine) playOperation(action string) error {
	if err := e.EnsureToken(); err != nil {
		return err
	}
	_, err := e.ubus("player_play_operation", "mediaplayer",
		map[string]any{"action": action, "media": "app_ios"})
	return err
}

// ---- 共享小工具（全包唯一一处定义）----

// str 取 map 的 string 值（缺失/类型不符返回空串）。
func str(v any) string {
	s, _ := v.(string)
	return s
}

// intOf 取 map 的 int 值。
func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return 0
	}
}

// descSuffix 渲染响应里的 description/desc 便于排错。
func descSuffix(m map[string]any) string {
	for _, k := range []string{"description", "desc"} {
		if s := str(m[k]); s != "" {
			return "（" + s + "）"
		}
	}
	return ""
}

// firstNonEmpty 返回第一个非空串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// readAll 读完并关闭（上限 4MB 防御）。
func readAll(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 4<<20))
	return string(b)
}

// base64Of 把 reader 内容转 base64 字符串（上限 1MB）。
func base64Of(r io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil || len(b) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

// regexpMustCompile panic-on-error 包装（包内常量正则）。
func regexpMustCompile(expr string) *regexp.Regexp {
	re, err := regexp.Compile(expr)
	if err != nil {
		panic(err)
	}
	return re
}

// urlValues 是 url.Values 的 string-map 便捷构造。
func urlValues(m map[string]string) url.Values {
	v := url.Values{}
	for k, val := range m {
		v.Set(k, val)
	}
	return v
}
