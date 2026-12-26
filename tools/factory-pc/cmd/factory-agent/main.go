package main

import (
	"bufio"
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

	finishCh := make(chan string, 1)
	var finishOnce sync.Once

	srv, err := agent.NewServer(agent.Options{
		FactoryCtlBin: *ctlBin,
		FactoryKey:    factoryKey,
		OnFinish: func(action string) {
			finishOnce.Do(func() {
				finishCh <- action
			})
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

	log.Printf("factory-agent %s 启动监听 %s（stage=%s, nonce=%s, key=%v）",
		buildinfo.Full(), *listen, stage, srv.BootNonce()[:8]+"...", factoryKey != "")

	execPower := func(action string) error {
		return runPowerAction(action, exec.LookPath, func(name string, args ...string) error {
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

// runAgentServer 协调 HTTP 服务、信号退出与出货后电源动作时序：
// 确保 HTTP 200 刷出后再关闭监听，且 Serve 返回后主协程阻塞等待 shutdownDone，
// 防止 main 提前退出导致 poweroff/reboot 永远未执行。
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
			// 信号到达时若已有出货收尾动作在队列中，优先承接该动作避免被抢退吞掉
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

// runPowerAction 优先走 systemctl（Debian nvr-os），无 systemctl 时回退 /sbin/poweroff 或 /sbin/reboot（Buildroot/BusyBox ipc-os）。
func runPowerAction(action string, lookPath func(string) (string, error), runCmd func(name string, args ...string) error) error {
	if action != "poweroff" && action != "reboot" {
		return fmt.Errorf("unsupported power action: %q", action)
	}
	if sc, err := lookPath("systemctl"); err == nil && strings.TrimSpace(sc) != "" {
		return runCmd(sc, action)
	}
	fallback := "/sbin/" + action
	if _, err := os.Stat(fallback); err != nil {
		if lp, lerr := lookPath(action); lerr == nil && strings.TrimSpace(lp) != "" {
			fallback = lp
		}
	}
	return runCmd(fallback)
}

// readFactoryConfKey 从 /etc/nvr/factory.conf 解析指定键，兼容 KEY=VALUE、export KEY=VALUE 与 : "${KEY:=VALUE}"。
func readFactoryConfKey(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	val := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		v, isDefault, ok := parseFactoryConfLine(sc.Text(), key)
		if !ok {
			continue
		}
		if isDefault {
			if val == "" {
				val = v
			}
		} else {
			val = v
		}
	}
	return val
}

func parseFactoryConfLine(rawLine, key string) (val string, isDefault bool, ok bool) {
	line := strings.TrimSpace(rawLine)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", false, false
	}
	// 形式 1：: "${KEY:=VALUE}" / : "${KEY:-VALUE}" / : ${KEY:=VALUE}
	if strings.HasPrefix(line, ":") && (len(line) == 1 || line[1] == ' ' || line[1] == '\t') {
		expr := parseShellRHS(strings.TrimSpace(line[1:]))
		for _, op := range []string{":=", ":-"} {
			prefix := "${" + key + op
			if strings.HasPrefix(expr, prefix) && strings.HasSuffix(expr, "}") {
				inner := expr[len(prefix) : len(expr)-1]
				return stripOuterQuotes(strings.TrimSpace(inner)), true, true
			}
		}
		return "", false, false
	}
	// 形式 2：export KEY=VALUE 或 KEY=VALUE
	if strings.HasPrefix(line, "export") && len(line) > 6 && (line[6] == ' ' || line[6] == '\t') {
		line = strings.TrimSpace(line[6:])
	}
	if !strings.HasPrefix(line, key+"=") {
		return "", false, false
	}
	rhs := strings.TrimSpace(strings.TrimPrefix(line, key+"="))
	return parseShellRHS(rhs), false, true
}

func stripOuterQuotes(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func parseShellRHS(rhs string) string {
	if rhs == "" {
		return ""
	}
	if rhs[0] == '"' || rhs[0] == '\'' {
		q := rhs[0]
		if end := strings.IndexByte(rhs[1:], q); end >= 0 {
			return rhs[1 : 1+end]
		}
		return strings.Trim(rhs, `"'`)
	}
	// 非引号值允许行尾空白后跟 # 注释
	if idx := strings.Index(rhs, " #"); idx >= 0 {
		rhs = rhs[:idx]
	}
	if idx := strings.Index(rhs, "\t#"); idx >= 0 {
		rhs = rhs[:idx]
	}
	return strings.TrimSpace(rhs)
}
