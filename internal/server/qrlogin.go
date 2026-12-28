package server

import (
	"net/http"
	"sync"

	"github.com/kbsonlong/xiaoai-music/internal/mina"
)

// QRLogin 扫码登录能力（原 v2 范围，用户指令提前）。由 *mina.Engine
// 实现；main 注入，nil = 不可用（端点返回 501）。
type QRLogin interface {
	StartQRLogin() (*mina.QRStart, error)
	PollQRLogin() mina.QRStatus
	Session() *mina.Session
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

// minaState 返回 /api/status 的登录态字段：ok=有会话；none=无会话
// （UI 据此显示扫码登录卡片）。未注入引擎时返回空（省略字段）。
func (s *Server) minaState() string {
	if s.qr == nil {
		return ""
	}
	if s.qr.Session() != nil {
		return "ok"
	}
	return "none"
}
