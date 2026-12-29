package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newStub 起一个记录每次上游请求的 httptest 桩，返回 Server 与请求记录。
// record 元素：method + path（含 query）+ body。默认全部回 {"ok":true}，
// 用例可用 override 覆写响应。
func newStub(t *testing.T, override func(method, path, body string) (int, string)) (*Server, *[]string) {
	t.Helper()
	var calls []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		if override != nil {
			code, bodyText := override(r.Method, r.URL.RequestURI(), string(b))
			w.WriteHeader(code)
			w.Write([]byte(bodyText))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(ts.Close)
	s := &Server{
		Base:    ts.URL,
		HTTP:    ts.Client(),
		Out:     &bytes.Buffer{},
		Version: "test",
	}
	return s, &calls
}

// rpc 向 Server 喂一行 JSON-RPC 并解析回包。返回 result/error 原始消息。
func rpc(t *testing.T, s *Server, line string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in := strings.NewReader(line + "\n")
	if err := s.Serve(ctx, in); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	out := s.Out.(*bytes.Buffer).String()
	var resp map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		t.Fatalf("回包不是合法 JSON: %q", out)
	}
	return resp
}

// callTool 构造 tools/call 请求并返回回包。
func callTool(t *testing.T, s *Server, name, args string) map[string]any {
	t.Helper()
	params := map[string]any{"name": name}
	if args != "" {
		params["arguments"] = json.RawMessage(args)
	}
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params,
	})
	return rpc(t, s, string(b))
}

// TestInitialize 校验协议版本回显与 serverInfo。
func TestInitialize(t *testing.T) {
	s, _ := newStub(t, nil)
	resp := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if resp["error"] != nil {
		t.Fatalf("initialize 报错: %v", resp["error"])
	}
	res := resp["result"].(map[string]any)
	if res["protocolVersion"] != "2025-03-26" {
		t.Fatalf("协议版本未回显: %v", res["protocolVersion"])
	}
	info := res["serverInfo"].(map[string]any)
	if info["name"] != "xiaoai-music-mcp" || info["version"] != "test" {
		t.Fatalf("serverInfo 不符: %v", info)
	}
}

// TestToolsList 校验 10 个 tool 注册、名称唯一、schema 存在。
func TestToolsList(t *testing.T) {
	s, _ := newStub(t, nil)
	resp := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	res := resp["result"].(map[string]any)
	raw, _ := json.Marshal(res["tools"])
	var tools []struct {
		Name        string         `json:"name"`
		InputSchema map[string]any `json:"inputSchema"`
	}
	if err := json.Unmarshal(raw, &tools); err != nil {
		t.Fatalf("tools 解析失败: %v", err)
	}
	want := []string{
		"music_status", "music_search", "music_play", "music_pause",
		"music_resume", "music_skip", "music_volume", "music_devices",
		"music_select_device", "music_rescan", "music_tts",
	}
	if len(tools) != len(want) {
		t.Fatalf("tool 数量 %d != %d", len(tools), len(want))
	}
	seen := map[string]bool{}
	for i, tool := range tools {
		if tool.Name != want[i] {
			t.Fatalf("tool[%d] = %s, want %s", i, tool.Name, want[i])
		}
		if seen[tool.Name] {
			t.Fatalf("tool 重名: %s", tool.Name)
		}
		seen[tool.Name] = true
		if tool.InputSchema == nil || tool.InputSchema["type"] != "object" {
			t.Fatalf("%s schema 缺失或非 object", tool.Name)
		}
	}
}

// TestToolDispatch 表驱动校验各 tool 到上游 REST 的转发：方法、路径、请求体。
func TestToolDispatch(t *testing.T) {
	cases := []struct {
		name     string
		tool     string
		args     string
		wantCall string // 期望的上游请求记录（method path body）
	}{
		{"状态", "music_status", "", "GET /api/status "},
		{"暂停", "music_pause", "", "POST /api/pause "},
		{"恢复", "music_resume", "", "POST /api/resume "},
		{"下一首", "music_skip", "", "POST /api/skip "},
		{"重扫曲库", "music_rescan", "", "POST /api/library/rescan "},
		{"设备列表", "music_devices", "", "GET /api/devices "},
		{"搜索", "music_search", `{"q":"晴天 周杰伦"}`, "GET /api/search?q=%E6%99%B4%E5%A4%A9+%E5%91%A8%E6%9D%B0%E4%BC%A6 "},
		{"点播", "music_play", `{"query":"周杰伦的晴天","now":true}`, `POST /api/play {"query":"周杰伦的晴天","trackId":"","now":true}`},
		{"精确点播", "music_play", `{"trackId":"t1"}`, `POST /api/play {"query":"","trackId":"t1","now":false}`},
		{"绝对音量", "music_volume", `{"volume":30}`, `POST /api/volume {"volume":30,"delta":null}`},
		{"相对音量", "music_volume", `{"delta":-10}`, `POST /api/volume {"volume":null,"delta":-10}`},
		{"选设备", "music_select_device", `{"deviceId":"d1"}`, `POST /api/device/select {"deviceId":"d1"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, calls := newStub(t, nil)
			resp := callTool(t, s, tc.tool, tc.args)
			if resp["error"] != nil {
				t.Fatalf("回包含协议错误: %v", resp["error"])
			}
			res := resp["result"].(map[string]any)
			if res["isError"] == true {
				t.Fatalf("tool 调用失败: %v", res["content"])
			}
			got := (*calls)[0]
			if got != tc.wantCall {
				t.Fatalf("上游请求不符:\n got  %q\n want %q", got, tc.wantCall)
			}
			// 透传内容保真：text 即上游响应原文。
			text := res["content"].([]any)[0].(map[string]any)["text"].(string)
			if text != `{"ok":true}` {
				t.Fatalf("透传内容不符: %q", text)
			}
		})
	}
}

// TestToolParamErrors 表驱动校验参数缺失时直接报错、不打上游。
func TestToolParamErrors(t *testing.T) {
	cases := []struct {
		name string
		tool string
		args string
	}{
		{"搜索空关键词", "music_search", `{"q":"  "}`},
		{"点播缺参", "music_play", `{}`},
		{"音量缺参", "music_volume", `{}`},
		{"选设备缺参", "music_select_device", `{"deviceId":""}`},
		{"播报缺文本", "music_tts", `{"text":"  "}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, calls := newStub(t, nil)
			resp := callTool(t, s, tc.tool, tc.args)
			res := resp["result"].(map[string]any)
			if res["isError"] != true {
				t.Fatalf("期望 isError=true，got %v", res)
			}
			if len(*calls) != 0 {
				t.Fatalf("参数错误不应打上游，got %v", *calls)
			}
		})
	}
}

// TestUnknownToolIsProtocolError 校验未知 tool 回协议级 -32602（非 isError 结果）。
func TestUnknownToolIsProtocolError(t *testing.T) {
	s, calls := newStub(t, nil)
	resp := callTool(t, s, "music_nothing", "")
	errMap, ok := resp["error"].(map[string]any)
	if !ok {
		t.Fatalf("未知 tool 应回协议错误，got %v", resp)
	}
	if errMap["code"].(float64) != -32602 {
		t.Fatalf("错误码不符: %v", errMap)
	}
	if len(*calls) != 0 {
		t.Fatalf("未知 tool 不应打上游，got %v", *calls)
	}
}

// TestUpstreamError 校验上游非 2xx 时错误原文进 isError 结果。
func TestUpstreamError(t *testing.T) {
	s, _ := newStub(t, func(method, path, body string) (int, string) {
		return http.StatusNotFound, `{"error":"没有可播放的音源"}`
	})
	resp := callTool(t, s, "music_play", `{"query":"不存在的歌"}`)
	res := resp["result"].(map[string]any)
	if res["isError"] != true {
		t.Fatalf("期望 isError=true: %v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "没有可播放的音源") {
		t.Fatalf("错误原文未透出: %q", text)
	}
}

// TestProtocolErrors 校验解析错误 -32700 与未知 method -32601。
func TestProtocolErrors(t *testing.T) {
	s, _ := newStub(t, nil)
	resp := rpc(t, s, `{not-json`)
	errMap := resp["error"].(map[string]any)
	if errMap["code"].(float64) != -32700 {
		t.Fatalf("解析错误码不符: %v", errMap)
	}

	s2, _ := newStub(t, nil)
	resp = rpc(t, s2, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`)
	errMap = resp["error"].(map[string]any)
	if errMap["code"].(float64) != -32601 {
		t.Fatalf("未知 method 错误码不符: %v", errMap)
	}
}

// TestNotificationNoReply 校验 notification（无 id）不产生回包。
func TestNotificationNoReply(t *testing.T) {
	s, _ := newStub(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Serve(ctx, strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if s.Out.(*bytes.Buffer).Len() != 0 {
		t.Fatalf("notification 不应回包: %q", s.Out.(*bytes.Buffer).String())
	}
}
