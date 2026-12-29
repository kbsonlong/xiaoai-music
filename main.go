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
	"strings"
	"syscall"
	"time"

	"github.com/kbsonlong/xiaoai-music/internal/agent"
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
		log.Printf("提示: 未配置 XM_MINA_USERNAME/XM_MINA_PASSWORD，可在 Web UI 用扫码登录（米家 App 扫码）")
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
		var dev *mina.Device
		if engine.DeviceUUID != "" {
			for i := range devs {
				if strings.EqualFold(devs[i].DeviceID, engine.DeviceUUID) {
					dev = &devs[i]
					break
				}
			}
		}
		if dev == nil {
			for i := range devs {
				if devs[i].Online() {
					dev = &devs[i]
					break
				}
			}
		}
		if dev == nil {
			dev = &devs[0]
		}
		if err := engine.SetSelectedDevice(*dev); err != nil {
			log.Printf("保存目标音箱失败: %v", err)
		} else {
			hardware, deviceID = dev.Hardware, dev.DeviceID
			log.Printf("目标音箱: %s (%s)", dev.DisplayName(), dev.Hardware)
		}
	}

	// 5) 仲裁者：唯一允许向音箱推流的组件。cfg.Volume<0 表示不自动设音量。
	arb := arbiter.New(engine, cfg.Volume, cfg.StatusPollInterval)
	arb.Start()

	// 6) 指令执行引擎：语音与 HTTP 共用同一 Resolver/arbiter。
	res := server.NewResolver(lib, net, fails, cfg.PublicBase)
	ctl := server.NewController(arb, res, cfg.Volume, nil)
	ctl.Start()

	// 7) 语音轮询：云端对话优先交给进行中的古诗课，其余记录交给 Parser。
	apiSrv := server.New(ctl, lib, arb)
	apiSrv.SetPoemTTS(server.NewMiPlayTTS(""))
	token := server.MinaTokenProvider(engine)
	agentHook := &agent.Hook{URL: cfg.AgentHookURL, Secret: cfg.AgentHookSecret}
	poller := voice.NewPoller(
		voice.WithInterval(cfg.VoicePollInterval),
		voice.WithFetcher(&voice.ConversationEndpoint{
			Hardware: hardware,
			DeviceID: deviceID,
			Target: func() (string, string) {
				if dev := engine.SelectedDevice(); dev != nil {
					return dev.Hardware, dev.DeviceID
				}
				return hardware, deviceID
			},
			Cookie: token,
		}),
		voice.WithHandler(ctl.Dispatch),
		voice.WithRecordHandler(apiSrv.PoemRecordHandler),
		voice.WithAgentHook(func(r voice.Record) {
			// Phase B：Parser 未识别的语音交给 Hermes 大脑（异步、快速返回）。
			agentHook.Notify(r.Query, cfg.DeviceUUID)
		}),
	)
	poller.Start()

	// 8) HTTP 服务：/api/*、/audio/、/health 走 server.Handler()；
	// 其余 GET 路径回落到 go:embed 的单页 Web UI（Task 17）。
	addr := ":" + strconv.Itoa(cfg.Port)
	// 扫码登录端点：*mina.Engine 实现 server.QRLogin 接口（Task 19+）。
	apiSrv.SetQRLogin(engine)
	api := apiSrv.Handler()
	uiRoot, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatalf("embed web: %v", err)
	}
	mux := http.NewServeMux()
	// 注意：全部 method-less。若这里用 "GET /api/"，POST /api/play 会被
	// 更宽的 "GET /"（回落 FileServer）截走；而 method-less 的 "/api/" 与
	// "GET /" 会因模式冲突 panic。路径特异性优先级保证 /api 等优先命中。
	mux.Handle("/api/", api)
	mux.Handle("/audio/", api)
	mux.Handle("/health", api)
	mux.Handle("/", http.FileServer(http.FS(uiRoot)))
	srv := &http.Server{Addr: addr, Handler: mux}
	log.Printf("Web UI: %s/", cfg.PublicBase)

	// 9) 优雅退出：信号先停接收新请求，再按依赖顺序收尾后台 goroutine。
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http: %v", err)
		}
	}()
	log.Printf("服务就绪: %s", cfg.PublicBase)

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
