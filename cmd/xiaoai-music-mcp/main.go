// xiaoai-music-mcp 是 MCP stdio 薄壳：从环境读上游地址，把 stdio 接到
// internal/mcp.Server。配置只用非密钥 env（XM_MCP_BASE_URL），默认指向
// Mac mini 上常驻的音乐服务。
package main

import (
	"bufio"
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/mcp"
)

// version 由构建注入即可覆盖，缺省 dev。
var version = "dev"

func main() {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("XM_MCP_BASE_URL")), "/")
	if base == "" {
		base = "http://192.168.3.18:58093"
	}
	srv := &mcp.Server{
		Base: base,
		// 客户端总超时兜底；单请求上限由 internal/mcp 按 tool 分级控制。
		HTTP:    &http.Client{Timeout: 90 * time.Second},
		Out:     bufio.NewWriter(os.Stdout),
		Version: version,
	}
	if err := srv.Serve(context.Background(), os.Stdin); err != nil {
		log.Fatalf("mcp serve: %v", err)
	}
}
