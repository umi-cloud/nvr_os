package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"umi-factory-pc/internal/agentclient"
	"umi-factory-pc/internal/config"
	"umi-factory-pc/internal/ledger"
	"umi-factory-pc/internal/pki"
	"umi-factory-pc/internal/web"
	"umi-factory-pc/internal/workflow"
)

func main() {
	cfgPath := flag.String("config", "factory-pc.yaml", "配置文件路径")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("配置错误: %v", err)
	}
	pkiClient, err := pki.NewClient(cfg.PKIURL, cfg.PKICAPath)
	if err != nil {
		log.Fatalf("初始化 PKI 客户端失败: %v", err)
	}
	agentClient := &agentclient.HTTPClient{
		Port:       cfg.AgentPort,
		FactoryKey: cfg.FactoryKey,
		Client:     &http.Client{Timeout: 30 * time.Second},
	}
	engine := &workflow.Engine{
		Agent:  agentClient,
		PKI:    pkiClient,
		Ledger: &ledger.Writer{Dir: cfg.LogDir},
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := web.NewServer(cfg, engine)
	srv.StartPolling(ctx)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	url := "http://" + cfg.ListenAddr
	log.Printf("UMI 产测工装已启动：%s（仅回环监听，板端端口：%d，PKI 上游：%s）", url, cfg.AgentPort, cfg.PKIURL)
	if cfg.AutoOpenWeb != nil && *cfg.AutoOpenWeb {
		go openBrowser(url)
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("HTTP 服务异常退出: %v", err)
	}
	fmt.Println("UMI 产测工装已退出")
}

func openBrowser(url string) {
	time.Sleep(400 * time.Millisecond)
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}
