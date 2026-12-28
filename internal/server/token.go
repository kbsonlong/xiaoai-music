package server

import (
	"errors"
	"fmt"

	"github.com/kbsonlong/xiaoai-music/internal/mina"
	"github.com/kbsonlong/xiaoai-music/internal/voice"
)

// MinaTokenProvider 把 mina.Engine 的会话管理接线成 voice 包需要的
// TokenProvider：每次取用前 EnsureToken（新鲜直接用 / passToken 续期 /
// 配了密码自动重登），成功后拼 userId/serviceToken cookie。
//
// 失败语义：登录态不可用（纯扫码过期等）返回错误，由 ConversationEndpoint
// 上抛 → Poller 记一次失败退避，下轮自动重试。
func MinaTokenProvider(e *mina.Engine) voice.TokenProvider {
	return func() (string, error) {
		if err := e.EnsureToken(); err != nil {
			return "", fmt.Errorf("mina token: %w", err)
		}
		s := e.Session()
		if s == nil || s.ServiceToken == "" {
			return "", errors.New("mina token: 会话为空")
		}
		return fmt.Sprintf("userId=%s; serviceToken=%s", s.UserID, s.ServiceToken), nil
	}
}
