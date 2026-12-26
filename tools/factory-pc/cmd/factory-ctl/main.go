package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"factory-pc/internal/agent"
	"factory-pc/internal/buildinfo"
	"factory-pc/internal/factoryctl"
	"factory-pc/internal/proto"
)

func main() {
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "agent":
			runAgentCLI(os.Args[2:])
			return
		case "version", "--version", "-version":
			fmt.Printf("factory-ctl %s\n", buildinfo.Full())
			return
		}
	}
	os.Exit(factoryctl.RunCLI(os.Args[1:]))
}

func runAgentCLI(args []string) {
	fs := flag.NewFlagSet("agent", flag.ExitOnError)
	defaultPort := fmt.Sprintf("%d", proto.DefaultAgentPort)
	if envPort := strings.TrimSpace(os.Getenv("FACTORY_AGENT_PORT")); envPort != "" {
		defaultPort = envPort
	}
	listen := fs.String("listen", ":"+defaultPort, "监听地址（默认 :18080）")
	showVersion := fs.Bool("version", false, "打印版本号并退出")
	_ = fs.Parse(args)

	if *showVersion {
		fmt.Printf("factory-ctl agent %s\n", buildinfo.Full())
		return
	}

	ctrl, cfgErr := factoryctl.NewController(factoryctl.DefaultPaths())
	if cfgErr != nil {
		log.Fatalf("加载板级产测配置失败，拒绝启动 factory-ctl agent: %v", cfgErr)
	}

	factoryKey := strings.TrimSpace(os.Getenv("FACTORY_AGENT_KEY"))
	if factoryKey == "" && ctrl.Cfg != nil {
		factoryKey = strings.TrimSpace(ctrl.Cfg.AgentKey)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	finishCh := make(chan string, 1)
	var finishOnce sync.Once

	srv, err := agent.NewServer(agent.Options{
		Controller: ctrl,
		FactoryKey: factoryKey,
		OnFinish: func(action string) {
			finishOnce.Do(func() {
				finishCh <- action
			})
		},
	})
	if err != nil {
		log.Fatalf("初始化 factory-ctl agent 失败: %v", err)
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

	log.Printf("factory-ctl agent %s 启动监听 %s（board=%s, stage=%s, nonce=%s, key=%v）",
		buildinfo.Full(), *listen, ctrl.Cfg.Board, stage, srv.BootNonce()[:8]+"...", factoryKey != "")

	execPower := func(action string) error {
		return runPowerAction(action, hasSystemdDir, exec.LookPath, func(name string, args ...string) error {
			out, err := exec.Command(name, args...).CombinedOutput()
			if err != nil {
				return fmt.Errorf("%w (%s)", err, strings.TrimSpace(string(out)))
			}
			return nil
		})
	}
	if err := runAgentServer(ctx, stop, ln, srv.Handler(), finishCh, 250*time.Millisecond, 1*time.Second, execPower); err != nil {
		log.Fatalf("HTTP 服务异常退出: %v", err)
	}
}

func hasSystemdDir() bool {
	st, err := os.Stat("/run/systemd/system")
	return err == nil && st.IsDir()
}

// runAgentServer 协调 HTTP 服务、信号退出与出货后电源动作时序：
// 先回 HTTP 200 并等待 250ms 刷出 -> Shutdown 彻底关闭 :18080 -> 等待 1s -> 执行 poweroff/reboot，
// action == "none" 时以退出码 0 正常自退（零残留进程）。
func runAgentServer(
	ctx context.Context,
	stop context.CancelFunc,
	ln net.Listener,
	handler http.Handler,
	finishCh <-chan string,
	flushWait time.Duration,
	powerWait time.Duration,
	execPower func(string) error,
) error {
	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		var pendingAction string
		select {
		case action := <-finishCh:
			pendingAction = action
			if flushWait > 0 {
				time.Sleep(flushWait)
			}
		case <-ctx.Done():
			select {
			case action := <-finishCh:
				pendingAction = action
			default:
			}
		}

		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = httpSrv.Shutdown(shutCtx)
		cancel()

		if pendingAction == "poweroff" || pendingAction == "reboot" {
			if powerWait > 0 {
				time.Sleep(powerWait)
			}
			if execPower != nil {
				if err := execPower(pendingAction); err != nil {
					log.Printf("执行出货后电源动作 %q 失败: %v", pendingAction, err)
				}
			}
		}
		if stop != nil {
			stop()
		}
	}()

	err := httpSrv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		if stop != nil {
			stop()
		}
		<-shutdownDone
		return err
	}
	<-shutdownDone
	return nil
}

// runPowerAction 检测 /run/systemd/system 存在则优先调 systemctl（失败自动回退 /sbin/<action>），
// 非 systemd 环境直接调 /sbin/<action>（不存在时再回退 LookPath）。
func runPowerAction(
	action string,
	isSystemd func() bool,
	lookPath func(string) (string, error),
	runCmd func(name string, args ...string) error,
) error {
	if action != "poweroff" && action != "reboot" {
		return fmt.Errorf("unsupported power action: %q", action)
	}
	if isSystemd != nil && isSystemd() {
		if sc, err := lookPath("systemctl"); err == nil && strings.TrimSpace(sc) != "" {
			if err := runCmd(sc, action); err == nil {
				return nil
			}
		}
	}
	fallback := "/sbin/" + action
	if _, err := os.Stat(fallback); err != nil {
		if lp, lerr := lookPath(action); lerr == nil && strings.TrimSpace(lp) != "" {
			fallback = lp
		}
	}
	return runCmd(fallback)
}
