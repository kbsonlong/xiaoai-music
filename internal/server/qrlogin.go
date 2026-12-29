package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/kbsonlong/xiaoai-music/internal/mina"
)

// QRLogin 扫码登录能力（原 v2 范围，用户指令提前）。由 *mina.Engine
// 实现；main 注入，nil = 不可用（端点返回 501）。
type QRLogin interface {
	StartQRLogin() (*mina.QRStart, error)
	PollQRLogin() mina.QRStatus
	SessionFresh() bool
	Devices() ([]mina.Device, error)
	SelectDevice(string) (*mina.Device, error)
	SelectedDevice() *mina.Device
}

// SetQRLogin 注入扫码登录实现（路由静态注册，注入任意时刻生效）。
func (s *Server) SetQRLogin(q QRLogin) { s.qr = q }

// qrPollSingleFlight 保证同一时刻只有一个 PollQRLogin 在飞：它是 30s+
// 的长轮询，且成功路径会换 token 落盘，并发调用既浪费又可能竞态。
type qrPollSingleFlight struct {
	mu sync.Mutex
}

// handleQRStart 处理 POST /api/login/qr/start：请求新二维码（米家 App
// 扫）。旧二维码直接作废（Engine 内部覆盖 pendingQR）。
// 响应：{qrImage, loginUrl, expiresInSec}；qrImage 为空时前端用
// loginUrl 自行渲染。
func (s *Server) handleQRStart(w http.ResponseWriter, r *http.Request) {
	if s.qr == nil {
		writeErr(w, http.StatusNotImplemented, "扫码登录不可用（未注入小米引擎）")
		return
	}
	start, err := s.qr.StartQRLogin()
	if err != nil {
		writeErr(w, http.StatusBadGateway, "获取登录二维码失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"qrImage":      start.QRImage,
		"loginUrl":     start.LoginURL,
		"expiresInSec": start.ExpiresInSec,
	})
}

// handleQRPoll 处理 GET /api/login/qr/status：长轮询一次扫码状态。
// 响应：{state: waiting|expired|done|failed, error?}。已有轮询在飞时
// 立即返回 waiting（前端顺序轮询，正常不会触发此分支）。
func (s *Server) handleQRPoll(w http.ResponseWriter, r *http.Request) {
	if s.qr == nil {
		writeErr(w, http.StatusNotImplemented, "扫码登录不可用（未注入小米引擎）")
		return
	}
	if !s.qrPoll.mu.TryLock() {
		writeJSON(w, http.StatusOK, map[string]any{"state": string(mina.QRWaiting)})
		return
	}
	defer s.qrPoll.mu.Unlock()
	st := s.qr.PollQRLogin()
	resp := map[string]any{"state": string(st.State)}
	if st.Error != "" {
		resp["error"] = st.Error
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDevices(w http.ResponseWriter, _ *http.Request) {
	if s.qr == nil {
		writeErr(w, http.StatusNotImplemented, "设备列表不可用（未注入小米引擎）")
		return
	}
	if !s.qr.SessionFresh() {
		writeErr(w, http.StatusUnauthorized, "小米账号未登录，请先扫码登录")
		return
	}
	devices, err := s.qr.Devices()
	if err != nil {
		writeErr(w, http.StatusBadGateway, "获取音箱列表失败: "+err.Error())
		return
	}
	selectedID := ""
	if selected := s.qr.SelectedDevice(); selected != nil {
		selectedID = selected.DeviceID
	}
	out := make([]deviceOption, 0, len(devices))
	for _, d := range devices {
		out = append(out, deviceOption{
			DeviceID: d.DeviceID,
			Name:     d.DisplayName(),
			Model:    d.Model,
			Hardware: d.Hardware,
			Presence: d.Presence,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": out, "selectedDeviceId": selectedID})
}

type deviceOption struct {
	DeviceID string `json:"deviceId"`
	Name     string `json:"name"`
	Model    string `json:"model"`
	Hardware string `json:"hardware"`
	Presence string `json:"presence"`
}

type deviceSelectRequest struct {
	DeviceID string `json:"deviceId"`
}

func (s *Server) handleDeviceSelect(w http.ResponseWriter, r *http.Request) {
	if s.qr == nil {
		writeErr(w, http.StatusNotImplemented, "设备选择不可用（未注入小米引擎）")
		return
	}
	if !s.qr.SessionFresh() {
		writeErr(w, http.StatusUnauthorized, "小米账号未登录，请先扫码登录")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var req deviceSelectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if strings.TrimSpace(req.DeviceID) == "" {
		writeErr(w, http.StatusBadRequest, "deviceId 不能为空")
		return
	}
	device, err := s.qr.SelectDevice(req.DeviceID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "选择音箱失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "device": deviceOption{
		DeviceID: device.DeviceID,
		Name:     device.DisplayName(),
		Model:    device.Model,
		Hardware: device.Hardware,
		Presence: device.Presence,
	}})
}

// minaState 返回 /api/status 的登录态字段：只有有效 serviceToken 才为 ok；
// 无效或缺失会话返回 none（UI 据此显示扫码登录卡片）。未注入引擎时省略字段。
func (s *Server) minaState() string {
	if s.qr == nil {
		return ""
	}
	if s.qr.SessionFresh() {
		return "ok"
	}
	return "none"
}
