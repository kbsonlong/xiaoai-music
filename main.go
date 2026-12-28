// xiaoai-music: single-binary music service for Xiaomi XiaoAI speakers.
//
// Combines the jukebox (local library + online sources + web/API requests)
// with voice triggering (polling the speaker conversation log) behind one
// playback arbiter, so there is exactly one component ever pushing streams
// to the speaker.
//
// 组装顺序（Task 16）：config → library → netease+FailCache → mina.Engine
// → arbiter(Start) → Controller(Start) → voice.Poller(Start) → HTTP 服务。
// 优雅退出：收到 SIGINT/SIGTERM 后依次收尾 HTTP → Poller → Controller
// → arbiter，保证不再向音箱推流后才退出。
package main

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/arbiter"
	"github.com/kbsonlong/xiaoai-music/internal/config"
	"github.com/kbsonlong/xiaoai-music/internal/library"
	"github.com/kbsonlong/xiaoai-music/internal/mina"
	"github.com/kbsonlong/xiaoai-music/internal/server"
	"github.com/kbsonlong/xiaoai-music/internal/source"
	"github.com/kbsonlong/xiaoai-music/internal/source/netease"
	"github.com/kbsonlong/xiaoai-music/internal/voice"
)

//go:embed web
var webFS embed.FS

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	log.Printf("xiaoai-music starting on :%d (public base %s)", cfg.Port, cfg.PublicBase)
	if cfg.MinaUsername == "" || cfg.MinaPassword == "" {
		// 纯扫码场景的 QR 登录端点是 v2 范围：当前版本只能靠已有的
		// mina-session.json 会话；失效后需要重新生成会话文件。
		log.Printf("提示: 未配置 XM_MINA_USERNAME/XM_MINA_PASSWORD，扫码登录端点为 v2 范围，本次运行依赖已有会话文件")
	}

	// 1) 本地曲库。
	lib, err := library.New(cfg.MusicDir)
	if err != nil {
		log.Fatalf("library: %v", err)
	}

	// 2) 在线源 + 废歌缓存（取链失败短暂拉黑，避免反复踩同一首）。
	net := netease.New()
	fails := source.NewFailCache(time.Now)

	// 3) 音箱引擎（会话文件落在 DataDir；用户名/密码非空时 token 失效可自动重登）。
	engine, err := mina.NewEngine(func(e *mina.Engine) {
		e.DataDir = cfg.DataDir
		e.DeviceUUID = cfg.DeviceUUID
		e.Username = cfg.MinaUsername
		e.Password = cfg.MinaPassword
		e.QRLoginOnly = cfg.MinaUsername == "" && cfg.MinaPassword == ""
	})
	if err != nil {
		log.Fatalf("mina: %v", err)
	}

	// 4) 预热登录并发现目标设备（对话记录接口需要 hardware/uid）。
	// 失败不致命：Poller 每轮自带退避重试，这里尽力而为只影响首轮时延。
	var hardware, deviceID string
	if err := engine.EnsureToken(); err != nil {
		log.Printf("mina 登录暂不可用（稍后自动重试）: %v", err)
	} else if devs, derr := engine.Devices(); derr != nil {
		log.Printf("设备发现失败（稍后重试）: %v", derr)
	} else if len(devs) == 0 {
		log.Printf("账号下没有在线音箱，语音指令不可用")
	} else {
		dev := devs[0]
		for _, d := range devs { // 指定了 UUID 就精确匹配
			if d.DeviceID == cfg.DeviceUUID {
				dev = d
				break
			}
		}
		hardware, deviceID = dev.Hardware, dev.DeviceID
		log.Printf("目标音箱: %s (%s)", dev.Name, dev.Hardware)
	}

	// 5) 仲裁者：唯一允许向音箱推流的组件。cfg.Volume<0 表示不自动设音量。
	arb := arbiter.New(engine, cfg.Volume, cfg.StatusPollInterval)
	arb.Start()

	// 6) 指令执行引擎：语音与 HTTP 共用同一 Resolver/arbiter。
	res := server.NewResolver(lib, net, fails, cfg.PublicBase)
	ctl := server.NewController(arb, res, cfg.Volume, nil)
	ctl.Start()

	// 7) 语音轮询：对话记录 → Parser → Dispatch（异步入队，快速返回）。
	token := server.MinaTokenProvider(engine)
	poller := voice.NewPoller(
		voice.WithInterval(cfg.VoicePollInterval),
		voice.WithFetcher(&voice.ConversationEndpoint{
			Hardware: hardware,
			DeviceID: deviceID,
			Cookie:   token,
		}),
		voice.WithHandler(ctl.Dispatch),
	)
	poller.Start()

	// 8) HTTP 服务：/api/*、/audio/、/health 走 server.Handler()；
	// 其余 GET 路径回落到 go:embed 的单页 Web UI（Task 17）。
	addr := ":" + strconv.Itoa(cfg.Port)
	api := server.New(ctl, lib, arb).Handler()
	uiRoot, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatalf("embed web: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", api)
	mux.Handle("/audio/", api)
	mux.Handle("/health", api)
	mux.Handle("GET /", http.FileServer(http.FS(uiRoot)))
	srv := &http.Server{Addr: addr, Handler: mux}
	log.Printf("Web UI: http://%s:%d/", publicHost(cfg.PublicBase), cfg.Port)

	// 9) 优雅退出：信号先停接收新请求，再按依赖顺序收尾后台 goroutine。
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http: %v", err)
		}
	}()
	log.Printf("服务就绪: http://%s:%d", publicHost(cfg.PublicBase), cfg.Port)

	<-ctx.Done()
	log.Printf("收到退出信号，开始收尾...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("http 关闭异常: %v", err)
	}
	poller.Close()
	ctl.Close()
	arb.Close()
	log.Printf("已退出")
}

// publicHost 从 PublicBase 里取主机名，用于启动日志的可点击地址。
func publicHost(publicBase string) string {
	for i := 0; i < len(publicBase); i++ { // 手工跳过 "http://"/"https://" 前缀
		if publicBase[i] == '/' && i > 0 && publicBase[i-1] == '/' {
			s := publicBase[i+1:]
			for j := 0; j < len(s); j++ {
				if s[j] == '/' {
					return s[:j]
				}
			}
			return s
		}
	}
	return publicBase
}
