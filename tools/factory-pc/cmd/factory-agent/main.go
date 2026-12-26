package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"factory-pc/internal/agent"
	"factory-pc/internal/buildinfo"
	"factory-pc/internal/proto"
)

func main() {
	defaultPort := fmt.Sprintf("%d", proto.DefaultAgentPort)
	if envPort := strings.TrimSpace(os.Getenv("FACTORY_AGENT_PORT")); envPort != "" {
		defaultPort = envPort
	}
	listen := flag.String("listen", ":"+defaultPort, "监听地址（默认 :18080）")
	ctlBin := flag.String("factory-ctl", agent.DefaultFactoryCtlBin, "factory-ctl 路径")
	showVersion := flag.Bool("version", false, "打印版本号并退出")
	flag.Parse()

	if *showVersion {
		fmt.Printf("factory-agent %s\n", buildinfo.Full())
		return
	}

	factoryKey := strings.TrimSpace(os.Getenv("FACTORY_AGENT_KEY"))
	if factoryKey == "" {
		factoryKey = readFactoryConfKey("/etc/nvr/factory.conf", "FACTORY_AGENT_KEY")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var httpSrv *http.Server
	srv, err := agent.NewServer(agent.Options{
		FactoryCtlBin: *ctlBin,
		FactoryKey:    factoryKey,
		OnFinish: func(action string) {
			// 确保 HTTP 200 响应先刷出再优雅停止监听并按 action 关机/重启
			time.Sleep(250 * time.Millisecond)
			if httpSrv != nil {
				shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = httpSrv.Shutdown(shutCtx)
				cancel()
			}
			if action == "poweroff" || action == "reboot" {
				time.Sleep(1 * time.Second)
				_ = exec.Command("systemctl", action).Run()
			}
			stop()
		},
	})
	if err != nil {
		log.Fatalf("初始化 factory-agent 失败: %v", err)
	}

	// 启动硬锁：shipped 或“空 stage + 非空 SN”老开发板立即退出，绝不监听端口
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	stage, _, err := srv.CheckAllowed(checkCtx)
	cancel()
	if err != nil {
		log.Fatalf("硬锁拒绝启动: %v", err)
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("监听 %s 失败: %v", *listen, err)
	}

	httpSrv = &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("factory-agent %s 启动监听 %s（stage=%s, nonce=%s, key=%v）",
		buildinfo.Full(), *listen, stage, srv.BootNonce()[:8]+"...", factoryKey != "")

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("HTTP 服务异常退出: %v", err)
	}
}

// readFactoryConfKey 从 /etc/nvr/factory.conf 解析 KEY=VALUE（支持引号与 : "${KEY:=...}" 形式）。
func readFactoryConfKey(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, key+"=") {
			val := strings.TrimSpace(strings.TrimPrefix(line, key+"="))
			return strings.Trim(val, `"'`)
		}
	}
	return ""
}
