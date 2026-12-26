//go:generate go run gen_versioninfo.go

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"factory-pc/internal/agentclient"
	"factory-pc/internal/buildinfo"
	"factory-pc/internal/config"
	"factory-pc/internal/dhcpserver"
	"factory-pc/internal/ledger"
	"factory-pc/internal/pki"
	"factory-pc/internal/pool"
	"factory-pc/internal/web"
	"factory-pc/internal/workflow"
)

func fatalStart(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Print(msg)
	showErrorDialog("UMI 产测工装启动失败", msg)
	os.Exit(1)
}

const maxRuntimeLogBytes = 20 << 20 // 20 MB 自动轮转，只保留 1 份备份

func setupRuntimeLog(logDir string) *os.File {
	if logDir == "" {
		return nil
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil
	}
	logPath := filepath.Join(logDir, "factory-pc.log")
	if info, err := os.Stat(logPath); err == nil && info.Size() >= maxRuntimeLogBytes {
		_ = os.Rename(logPath, logPath+".1")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil
	}
	log.SetOutput(io.MultiWriter(os.Stderr, f))
	return f
}

func isExistingInstance(url string) bool {
	cli := &http.Client{Timeout: time.Second}
	// 带 probe=1 避免重复启动探测误取消原实例正在进行的关窗退出宽限定时器
	resp, err := cli.Get(url + "/api/state?probe=1")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func main() {
	cfgPath := flag.String("config", "factory-pc.yaml", "配置文件路径")
	showVersion := flag.Bool("version", false, "打印版本号并退出")
	setupNICHelper := flag.Bool("setup-nic-helper", false, "内部提权子命令：配置直通网卡静态 IP 与 Windows 防火墙")
	helperNIC := flag.String("nic", "", "直通网卡名称")
	helperIP := flag.String("ip", "", "直通网卡静态 IP")
	helperMask := flag.String("mask", "", "直通网卡子网掩码")
	helperResult := flag.String("result-file", "", "执行结果 JSON 输出路径")
	flag.Parse()

	if *showVersion {
		fmt.Printf("factory-pc %s\n", buildinfo.Full())
		return
	}

	if *setupNICHelper {
		os.Exit(dhcpserver.RunSetupNICHelper(*helperNIC, *helperIP, *helperMask, *helperResult))
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fatalStart("配置错误（%s）：%v", *cfgPath, err)
	}

	url := "http://" + cfg.ListenAddr
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		if isExistingInstance(url) {
			if focusExistingWindow("UMI 产线工具") {
				return
			}
			showInfoDialog("UMI 产线工具已在运行", fmt.Sprintf("产测工装已在运行（%s）。\n请切换至已打开的产测窗口，勿重复启动。", url))
			return
		}
		fatalStart("监听本地端口 %s 失败：%v", cfg.ListenAddr, err)
	}
	if lf := setupRuntimeLog(cfg.LogDir); lf != nil {
		defer func() { _ = lf.Close() }()
	}

	pkiClient, err := pki.NewClient(cfg.PKIURL, cfg.PKICAPath)
	if err != nil {
		fatalStart("初始化 PKI 客户端失败：%v", err)
	}
	agentClient := &agentclient.HTTPClient{
		Port:       cfg.AgentPort,
		FactoryKey: cfg.FactoryKey,
		Client: &http.Client{
			Timeout: 70 * time.Second,
			// 产线高频拔插换板，禁用板端长连接复用避免陈旧连接触发 EOF
			Transport: &http.Transport{
				DisableKeepAlives: true,
			},
		},
	}
	engine := &workflow.Engine{
		Agent:  agentClient,
		PKI:    pkiClient,
		Ledger: &ledger.Writer{Dir: cfg.LogDir},
	}

	poolStore, err := pool.Open(cfg.LogDir)
	if err != nil {
		fatalStart("加载 SN/MAC 号池失败：%v", err)
	}
	if res, imported, err := poolStore.ImportFileIfEmpty(cfg.PoolFile); err != nil {
		fatalStart("导入配置号池失败：%v", err)
	} else if imported {
		log.Printf("已从配置自动导入号池 %s：共 %d 条（待用 %d，历史台账已用 %d）", res.SourceName, res.Total, res.Pending, res.AlreadyUsed)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	prefs := web.LoadPrefs(cfg.LogDir)
	if cfg.Operator == "" && prefs.Operator != "" {
		cfg.Operator = prefs.Operator
	}

	initDHCP := dhcpserver.Options{
		Interface:  cfg.DHCP.Interface,
		ServerIP:   cfg.DHCP.ServerIP,
		SubnetMask: cfg.DHCP.SubnetMask,
		PoolStart:  cfg.DHCP.PoolStart,
		PoolEnd:    cfg.DHCP.PoolEnd,
		LeaseSec:   cfg.DHCP.LeaseSec,
	}
	autoStartDHCP := cfg.DHCP.Enabled
	if initDHCP.Interface == "" && prefs.DHCP.Interface != "" {
		initDHCP = prefs.DHCP
		if !autoStartDHCP && prefs.DHCPAutoStart {
			autoStartDHCP = true
		}
	}

	dhcpMgr := dhcpserver.NewManager(initDHCP)
	defer dhcpMgr.Stop()
	if autoStartDHCP && initDHCP.Interface != "" {
		if err := dhcpMgr.Start(ctx, initDHCP); err != nil {
			log.Printf("自动启动内置 DHCP 失败（可在网页大屏手动配置后启动）：%v", err)
		} else {
			log.Printf("内置 DHCPv4 已自动启动：网卡 %s（%s，地址池 %s–%s）",
				initDHCP.Interface, initDHCP.ServerIP, initDHCP.PoolStart, initDHCP.PoolEnd)
		}
	}

	srv := web.NewServer(cfg, engine)
	srv.Prefs = prefs
	srv.Pool = poolStore
	srv.DHCP = dhcpMgr
	srv.OnShutdown = stop
	srv.OnOpenLogDir = openDirectoryInExplorer
	srv.StartPolling(ctx)

	httpSrv := &http.Server{
		Handler:           web.GuardLocal(srv.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("UMI 产测工装 %s 已启动：%s（仅回环监听，板端端口：%d，PKI 上游：%s）", buildinfo.Full(), url, cfg.AgentPort, cfg.PKIURL)
	cleanupUI := func() {}
	if cfg.AutoOpenWeb != nil && *cfg.AutoOpenWeb {
		cleanupUI = launchUI(ctx, url, srv.RequestUIClose)
	}
	defer func() { cleanupUI() }()

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			_ = httpSrv.Close()
		}
	}()

	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		fatalStart("HTTP 服务异常退出：%v", err)
	}
	<-shutdownDone
	log.Print("UMI 产测工装已退出")
}
