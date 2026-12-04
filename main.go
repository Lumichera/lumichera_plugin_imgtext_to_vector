package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"lumichera_plugin_imgtext_to_vector/panel"
)

func main() {
	listenAddr := flag.String("listen", "127.0.0.1:18090", "本地管理面板监听地址（默认仅监听回环 127.0.0.1:18090）")
	panelAuthToken := flag.String("panel-auth-token", "", "管理面板访问鉴权令牌（非回环地址监听时必填，也可通过 LUMICHERA_PANEL_AUTH_TOKEN 设置）")
	configPath := flag.String("config", "panel-config.json", "面板配置文件路径")
	pkgDir := flag.String("pkg-dir", "src", "扩展包目录路径")
	noBrowser := flag.Bool("no-browser", false, "启动时不自动打开浏览器")
	flag.Parse()

	authTok := strings.TrimSpace(*panelAuthToken)
	if authTok == "" {
		authTok = strings.TrimSpace(os.Getenv("LUMICHERA_PANEL_AUTH_TOKEN"))
	}
	if !panel.IsLoopbackListenAddr(*listenAddr) && authTok == "" {
		log.Fatalf("refusing to listen on non-loopback address %q without --panel-auth-token (or LUMICHERA_PANEL_AUTH_TOKEN)", *listenAddr)
	}

	absPkgDir, err := filepath.Abs(*pkgDir)
	if err != nil {
		log.Fatalf("resolve pkg-dir: %v", err)
	}
	store, err := panel.OpenConfigStore(*configPath)
	if err != nil {
		log.Fatalf("open config: %v", err)
	}

	mgr := panel.NewServiceManager(store, absPkgDir)
	srv := panel.NewServer(store, mgr, panel.NewLumicheraServiceClient(), absPkgDir)
	if authTok != "" {
		srv.SetPanelAuthToken(authTok)
	}
	reg := srv.Registration()

	if mv := reg.ManifestView(); !mv.Valid {
		log.Printf("警告: Manifest 校验未通过，注册操作将被严格阻断: %s", mv.Error)
	}

	// 启动时先同步完成上次未完成停服/注销遗留的持久化 orphan 清理（仅清理过期/非活跃绑定，
	// 对 desired_state=registered 的同绑定快照交由后续 reconcileOnce 确认后移除），
	// 完成或超时后再开启管理服务与 AutoStart，避免启动恢复与自动注册并发交错。
	{
		recCtx, recCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := reg.RecoverPendingCleanups(recCtx); err != nil {
			log.Printf("启动恢复残留远端快照清理未全部完成: %v", err)
		}
		recCancel()
	}

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", *listenAddr, err)
	}
	url := "http://" + ln.Addr().String()
	log.Printf("本地管理面板已启动: %s", url)

	if store.Get().AutoStart {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := mgr.Start(ctx); err != nil {
				log.Printf("自动启动服务失败: %v", err)
				return
			}
			reg.OnServiceStarted()
		}()
	}

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(ln)
	}()

	if !*noBrowser {
		go func() {
			time.Sleep(250 * time.Millisecond)
			openBrowser(url)
		}()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("panel server error: %v", err)
		}
	case <-sigCh:
		log.Printf("收到退出信号：先停止接收管理 API，再等待活跃注册补偿并统一注销...")
		reg.BeginShutdown()
		httpCtx, httpCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpSrv.Shutdown(httpCtx)
		httpCancel()

		if err := reg.UnregisterAllBeforeStop(context.Background()); err != nil {
			log.Printf("退出前注销未全部完成（已保留持久化快照供重启后恢复）: %v", err)
		}
		if mgr.Snapshot().Running {
			log.Printf("正在停止本地推理服务...")
			if err := mgr.Stop(); err != nil {
				log.Printf("停止本地推理服务失败: %v", err)
			}
		}
	}
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	_ = cmd.Start()
}
