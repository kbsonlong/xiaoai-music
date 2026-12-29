// Package mcp 实现 xiaoai-music 的 MCP stdio 服务器（Phase A：Agent 直控）。
// 把本地 REST 控制面包装成 MCP tools，供 Hermes 等 Agent 经 stdio JSON-RPC
// 调用；零第三方依赖，逐行读请求、逐条回写（MCP stdio = 换行分隔 JSON-RPC 2.0）。
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Server 是零依赖 MCP stdio 服务器。上游为 xiaoai-music HTTP API；
// Out 默认 stdout（测试可注入 buffer），HTTP 客户端由 main 注入。
type Server struct {
	Base    string       // 上游 base URL，无尾斜杠
	HTTP    *http.Client // 共享客户端；单请求超时按 tool 分级（call 内 ctx 控制）
	Out     io.Writer    // JSON-RPC 响应输出
	Version string       // serverInfo.version
}

// tool 是单个 MCP tool 定义：schema 供 tools/list 透出，Run 转发上游。
type tool struct {
	Name string
	Desc string
	// Schema 是该 tool 入参的 JSON Schema（properties/required）。
	Schema map[string]any
	// Timeout 是调用上游的单请求上限：play/search 涉在线解析取长超时。
	Timeout time.Duration
	Run     func(s *Server, ctx context.Context, args json.RawMessage) (any, error)
}

// longTimeout 覆盖在线搜索+取链（参考 Resolver 硬超时 60s，留余量）。
const longTimeout = 75 * time.Second

// shortTimeout 是纯本地指令（pause/skip/volume/status 等）的上限。
const shortTimeout = 15 * time.Second

// tools 返回全部 tool 定义。顺序即 tools/list 顺序。
func (s *Server) tools() []tool {
	return []tool{
		{
			Name:    "music_status",
			Desc:    "查询播放器状态：是否在播/暂停、音量、当前曲目、队列、mina 登录态",
			Schema:  map[string]any{"type": "object", "properties": map[string]any{}},
			Timeout: shortTimeout,
			Run: func(s *Server, ctx context.Context, _ json.RawMessage) (any, error) {
				return s.call(ctx, http.MethodGet, "/api/status", nil)
			},
		},
		{
			Name: "music_search",
			Desc: "按关键词搜索曲目（本地+在线候选列表，只列表不播放）",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"q": map[string]any{"type": "string", "description": "搜索关键词，如：晴天 周杰伦"},
				},
				"required": []string{"q"},
			},
			Timeout: longTimeout,
			Run: func(s *Server, ctx context.Context, args json.RawMessage) (any, error) {
				var a struct {
					Q string `json:"q"`
				}
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, fmt.Errorf("参数不是合法 JSON: %w", err)
				}
				a.Q = strings.TrimSpace(a.Q)
				if a.Q == "" {
					return nil, fmt.Errorf("q 不能为空")
				}
				return s.call(ctx, http.MethodGet, "/api/search?q="+url.QueryEscape(a.Q), nil)
			},
		},
		{
			Name: "music_play",
			Desc: "点播曲目：query 为自然语言（本地优先+在线兜底）；trackId 为本地曲库精确点播（须先 music_search 拿 id）。now=true 打断当前播放立即播，false 追加队列",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":   map[string]any{"type": "string", "description": "自然语言点播，如：周杰伦的晴天"},
					"trackId": map[string]any{"type": "string", "description": "本地曲目 ID（music_search 结果中的 id）"},
					"now":     map[string]any{"type": "boolean", "description": "true=立即打断播放（默认 true）"},
				},
			},
			Timeout: longTimeout,
			Run: func(s *Server, ctx context.Context, args json.RawMessage) (any, error) {
				var a struct {
					Query   string `json:"query"`
					TrackID string `json:"trackId"`
					Now     bool   `json:"now"`
				}
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, fmt.Errorf("参数不是合法 JSON: %w", err)
				}
				if a.Query == "" && a.TrackID == "" {
					return nil, fmt.Errorf("query 或 trackId 必填其一")
				}
				return s.call(ctx, http.MethodPost, "/api/play", a)
			},
		},
		{
			Name:    "music_pause",
			Desc:    "暂停播放",
			Schema:  map[string]any{"type": "object", "properties": map[string]any{}},
			Timeout: shortTimeout,
			Run: func(s *Server, ctx context.Context, _ json.RawMessage) (any, error) {
				return s.call(ctx, http.MethodPost, "/api/pause", nil)
			},
		},
		{
			Name:    "music_resume",
			Desc:    "恢复播放",
			Schema:  map[string]any{"type": "object", "properties": map[string]any{}},
			Timeout: shortTimeout,
			Run: func(s *Server, ctx context.Context, _ json.RawMessage) (any, error) {
				return s.call(ctx, http.MethodPost, "/api/resume", nil)
			},
		},
		{
			Name:    "music_skip",
			Desc:    "跳到队列下一首",
			Schema:  map[string]any{"type": "object", "properties": map[string]any{}},
			Timeout: shortTimeout,
			Run: func(s *Server, ctx context.Context, _ json.RawMessage) (any, error) {
				return s.call(ctx, http.MethodPost, "/api/skip", nil)
			},
		},
		{
			Name: "music_volume",
			Desc: "设置音量：volume=绝对值(0-100) 或 delta=相对增减（如 -10），二选一",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"volume": map[string]any{"type": "integer", "description": "绝对音量 0-100"},
					"delta":  map[string]any{"type": "integer", "description": "相对增减，如 10 / -10"},
				},
			},
			Timeout: shortTimeout,
			Run: func(s *Server, ctx context.Context, args json.RawMessage) (any, error) {
				var a struct {
					Volume *int `json:"volume"`
					Delta  *int `json:"delta"`
				}
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, fmt.Errorf("参数不是合法 JSON: %w", err)
				}
				if a.Volume == nil && a.Delta == nil {
					return nil, fmt.Errorf("volume 或 delta 必填其一")
				}
				return s.call(ctx, http.MethodPost, "/api/volume", a)
			},
		},
		{
			Name:    "music_devices",
			Desc:    "列出账号下的音箱设备及当前选中设备（须已扫码登录）",
			Schema:  map[string]any{"type": "object", "properties": map[string]any{}},
			Timeout: shortTimeout,
			Run: func(s *Server, ctx context.Context, _ json.RawMessage) (any, error) {
				return s.call(ctx, http.MethodGet, "/api/devices", nil)
			},
		},
		{
			Name: "music_select_device",
			Desc: "选择目标音箱（deviceId 来自 music_devices），选中后持久化",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"deviceId": map[string]any{"type": "string", "description": "音箱设备 ID"},
				},
				"required": []string{"deviceId"},
			},
			Timeout: shortTimeout,
			Run: func(s *Server, ctx context.Context, args json.RawMessage) (any, error) {
				var a struct {
					DeviceID string `json:"deviceId"`
				}
				if err := json.Unmarshal(args, &a); err != nil {
					return nil, fmt.Errorf("参数不是合法 JSON: %w", err)
				}
				if strings.TrimSpace(a.DeviceID) == "" {
					return nil, fmt.Errorf("deviceId 不能为空")
				}
				return s.call(ctx, http.MethodPost, "/api/device/select", a)
			},
		},
		{
			Name:    "music_rescan",
			Desc:    "重新扫描本地曲库",
			Schema:  map[string]any{"type": "object", "properties": map[string]any{}},
			Timeout: shortTimeout,
			Run: func(s *Server, ctx context.Context, _ json.RawMessage) (any, error) {
				return s.call(ctx, http.MethodPost, "/api/library/rescan", nil)
			},
		},
		{
			Name: "music_tts",
			Desc: "让小爱音箱播报一段文字（≤200字，用于回答用户提问或播报提示）",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{"type": "string", "description": "要播报的文本"},
				},
				"required": []string{"text"},
			},
			Timeout: longTimeout,
			Run: func(s *Server, ctx context.Context, args json.RawMessage) (any, error) {
				var req struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal(args, &req); err != nil {
					return nil, err
				}
				if strings.TrimSpace(req.Text) == "" {
					return nil, errors.New("text 必填")
				}
				return s.call(ctx, http.MethodPost, "/api/tts", args)
			},
		},
	}
}

// Serve 是 stdio 主循环：逐行读 JSON-RPC 请求，notification 不回包，
// 其余逐条回写。读错误（非 EOF）向上返回。
func (s *Server) Serve(ctx context.Context, in io.Reader) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		s.handleLine(ctx, line)
	}
	return sc.Err()
}

// handleLine 处理单行 JSON-RPC：解析失败回 -32700；notification（无 id）
// 不回包；未知 method 回 -32601；tools/call 的业务失败按 MCP 约定放
// result.isError（模型可见），协议级错误才用 error 对象。
func (s *Server) handleLine(ctx context.Context, line []byte) {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		s.write(map[string]any{
			"jsonrpc": "2.0", "id": nil,
			"error": map[string]any{"code": -32700, "message": "解析错误: " + err.Error()},
		})
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return // notification（如 notifications/initialized）：无需响应
	}
	result, code, errMsg := s.dispatch(ctx, req.Method, req.Params)
	resp := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID)}
	if errMsg != "" {
		resp["error"] = map[string]any{"code": code, "message": errMsg}
	} else {
		resp["result"] = result
	}
	s.write(resp)
}

// dispatch 按 method 分发。返回 (result, errCode, errMsg)；errMsg 非空即协议级错误。
func (s *Server) dispatch(ctx context.Context, method string, params json.RawMessage) (any, int, string) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2024-11-05"
		}
		// 回显客户端协议版本，兼容性最好；能力只声明 tools。
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "xiaoai-music-mcp", "version": s.Version},
		}, 0, ""
	case "ping":
		return map[string]any{}, 0, ""
	case "tools/list":
		out := make([]map[string]any, 0, 10)
		for _, t := range s.tools() {
			out = append(out, map[string]any{
				"name":        t.Name,
				"description": t.Desc,
				"inputSchema": t.Schema,
			})
		}
		return map[string]any{"tools": out}, 0, ""
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, -32602, "tools/call 参数解析失败: " + err.Error()
		}
		var t *tool
		for i := range s.tools() {
			if s.tools()[i].Name == p.Name {
				t = &s.tools()[i]
				break
			}
		}
		if t == nil {
			return nil, -32602, "未知 tool: " + p.Name
		}
		if len(p.Arguments) == 0 {
			p.Arguments = json.RawMessage("{}")
		}
		tctx, cancel := context.WithTimeout(ctx, t.Timeout)
		defer cancel()
		res, err := t.Run(s, tctx, p.Arguments)
		if err != nil {
			// 业务失败：isError=true 让模型看到原文自行纠偏。
			return map[string]any{
				"content": []map[string]any{{"type": "text", "text": "调用失败: " + err.Error()}},
				"isError": true,
			}, 0, ""
		}
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(res.(json.RawMessage))}},
		}, 0, ""
	default:
		return nil, -32601, "未知 method: " + method
	}
}

// call 转发上游 REST：非 2xx 提取 {"error":...} 返回可读错误；2xx 原样
// 透传响应体（json.RawMessage 保真，模型拿到与 Web UI 相同的数据形状）。
func (s *Server) call(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Base+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, err // 含 ctx 超时：连接拒绝/超时原文透出
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return nil, fmt.Errorf("上游 %d: %s", resp.StatusCode, e.Error)
		}
		return nil, fmt.Errorf("上游 %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	return json.RawMessage(data), nil
}

// flusher 由 bufio.Writer 实现：每条响应写完立即刷出，避免 Agent 端等超时。
type flusher interface{ Flush() error }

// write 序列化并回写一行响应（换行结尾）。
func (s *Server) write(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	s.Out.Write(append(b, '\n'))
	if f, ok := s.Out.(flusher); ok {
		f.Flush()
	}
}
