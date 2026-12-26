package factoryctl

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

// RunCLI 作为 multi-call `factory-ctl` 入口执行全部产测子命令并返回约定退出码。
func RunCLI(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runCLIWithPaths(ctx, DefaultPaths(), args)
}

// RunProvisionCLI 作为 multi-call `provision` 软链入口，等价于 `factory-ctl provision`（兼容 `provision show`）。
func RunProvisionCLI(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	paths := DefaultPaths()
	if len(args) == 1 && args[0] == "show" {
		ctrl, _ := NewController(paths)
		info, err := ctrl.GetStage(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		fmt.Printf("SN : %s\n", info.SN)
		if info.MAC1 != "" {
			if info.MAC2 != "" {
				fmt.Printf("MAC: %s  %s\n", info.MAC1, info.MAC2)
			} else {
				fmt.Printf("MAC: %s\n", info.MAC1)
			}
		}
		return ExitOK
	}
	return runCLIWithPaths(ctx, paths, append([]string{"provision"}, args...))
}

func runCLIWithPaths(ctx context.Context, paths Paths, args []string) int {
	if len(args) == 0 {
		printUsage()
		return ExitUsage
	}
	cmd := args[0]
	rest := args[1:]

	ctrl, cfgErr := NewController(paths)

	switch cmd {
	case "boot":
		res, err := ctrl.Boot(ctx, cfgErr)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		if res.Warning != "" {
			fmt.Fprintln(os.Stderr, "WARN:", res.Warning)
		}
		fmt.Printf("stage=%s mode=%s active=%v agent_enabled=%v\n",
			emptyPlaceholder(res.Stage), res.Mode, res.Active, res.AgentEnabled)
		return ExitOK

	case "auto":
		if err := ctrl.Auto(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			// 与原约定一致：auto 在测试/老化失败时退出 0 以免 systemd 循环拉起，结论写于持久化文件
			return ExitOK
		}
		return ExitOK

	case "stage":
		if len(rest) == 0 || (len(rest) == 1 && rest[0] == "get") {
			info, err := ctrl.GetStage(ctx)
			if err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return ExitCode(err)
			}
			fmt.Print(FormatStageInfo(info))
			return ExitOK
		}
		if len(rest) == 2 && rest[0] == "set" {
			if err := ctrl.SetStage(ctx, rest[1]); err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return ExitCode(err)
			}
			fmt.Printf("stage -> %s (takes effect after reboot)\n", rest[1])
			return ExitOK
		}
		printUsage()
		return ExitUsage

	case "result":
		fmt.Print(ctrl.ReadResultRaw())
		return ExitOK

	case "profile":
		if cfgErr != nil {
			fmt.Fprintln(os.Stderr, cfgErr.Error())
			return ExitUsage
		}
		out := map[string]any{
			"board":        ctrl.Cfg.Board,
			"os_family":    ctrl.Cfg.OSFamily,
			"capabilities": ctrl.Cfg.Capabilities.ToProto(),
			"has_override": ctrl.Cfg.HasOverride,
		}
		raw, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(raw))
		return ExitOK

	case "status":
		info, _ := ctrl.GetStage(ctx)
		out := map[string]any{
			"board":   ctrl.Profile().Board,
			"boot_id": ctrl.ReadBootID(),
			"vendor":  info,
			"summary": ctrl.ReadSummary(),
		}
		if ctrl.Cfg != nil {
			out["os_family"] = ctrl.Cfg.OSFamily
			out["capabilities"] = ctrl.Cfg.Capabilities.ToProto()
		}
		raw, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(raw))
		return ExitOK

	case "led":
		if len(rest) != 1 {
			fmt.Fprintln(os.Stderr, "usage: factory-ctl led <off|busy|finish_wait|aging|pass|fail>")
			return ExitUsage
		}
		if err := ctrl.LED.Set(rest[0]); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		return ExitOK
	}

	// 以下子命令必须具备有效板级配置
	if cfgErr != nil {
		fmt.Fprintf(os.Stderr, "board config error: %v\n", cfgErr)
		return ExitUsage
	}

	switch cmd {
	case "test":
		summary, err := ctrl.RunTests(ctx, rest)
		for _, it := range summary.Items {
			st := "OK"
			if it.Skip {
				st = "SKIP"
			} else if !it.Pass {
				st = "FAIL"
			}
			fmt.Printf("%-4s  %-10s %3ds  %s\n", st, it.Item, it.Sec, it.Msg)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		return ExitOK

	case "provision":
		var opts ProvisionOptions
		var pos []string
		for _, a := range rest {
			switch a {
			case "--defer-pass":
				opts.DeferPass = true
			default:
				if strings.HasPrefix(a, "-") {
					fmt.Fprintf(os.Stderr, "unknown option: %s\n", a)
					return ExitUsage
				}
				pos = append(pos, a)
			}
		}
		if len(pos) < 2 || len(pos) > 3 {
			fmt.Fprintln(os.Stderr, "usage: factory-ctl provision [--defer-pass] <SN> <MAC1> [MAC2]")
			return ExitUsage
		}
		opts.SN = pos[0]
		opts.MAC1 = pos[1]
		if len(pos) == 3 {
			opts.MAC2 = pos[2]
		}
		res, err := ctrl.Provision(ctx, opts)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		fmt.Printf("provisioned=%v stage=%s sn=%s\n", res.Provisioned, res.Stage, res.SN)
		return ExitOK

	case "csr":
		var sn, mac1 string
		if len(rest) >= 1 {
			sn = rest[0]
		}
		if len(rest) >= 2 {
			mac1 = rest[1]
		}
		out, err := ctrl.CSR(ctx, sn, mac1)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		fmt.Print(out)
		return ExitOK

	case "cert-install":
		if len(rest) < 1 || len(rest) > 3 {
			fmt.Fprintln(os.Stderr, "usage: factory-ctl cert-install <cert.pem> [ca-chain.pem] [SN]")
			return ExitUsage
		}
		ca, sn := "", ""
		if len(rest) >= 2 {
			ca = rest[1]
		}
		if len(rest) >= 3 {
			sn = rest[2]
		}
		if err := ctrl.CertInstall(ctx, rest[0], ca, sn); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		fmt.Println("installed")
		return ExitOK

	case "cert-verify":
		sn := ""
		if len(rest) >= 1 {
			sn = rest[0]
		}
		out, err := ctrl.CertVerify(ctx, sn)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		if out != "" {
			fmt.Println(out)
		} else {
			fmt.Println("cert verify ok")
		}
		return ExitOK

	case "aging":
		if err := ctrl.Aging(ctx, AgingRunOptions{}); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		fmt.Println("aging PASS, stage -> aging-pass")
		return ExitOK

	case "qc":
		doFinish := true
		for _, a := range rest {
			switch a {
			case "--no-finish":
				doFinish = false
			default:
				fmt.Fprintf(os.Stderr, "unknown option: %s\n", a)
				return ExitUsage
			}
		}
		if err := ctrl.RunQC(ctx, doFinish); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		fmt.Println("qc PASS")
		return ExitOK

	case "finish":
		opts := FinishOptions{Action: "poweroff"}
		for _, a := range rest {
			switch a {
			case "--poweroff":
				opts.Action = "poweroff"
			case "--reboot":
				opts.Action = "reboot"
			case "--no-poweroff":
				opts.Action = "none"
			default:
				fmt.Fprintf(os.Stderr, "unknown option: %s\n", a)
				return ExitUsage
			}
		}
		if err := ctrl.Finish(ctx, opts); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return ExitCode(err)
		}
		fmt.Println("finished, stage -> shipped")
		return ExitOK

	default:
		printUsage()
		return ExitUsage
	}
}

func emptyPlaceholder(s string) string {
	if strings.TrimSpace(s) == "" {
		return "<empty>"
	}
	return s
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `usage: factory-ctl <command>
  boot | auto
  test [item...]
  result
  provision [--defer-pass] <SN> <MAC1> [MAC2]
  csr [SN] [MAC1]
  cert-install <cert.pem> [ca-chain.pem] [SN]
  cert-verify [SN]
  aging
  qc [--no-finish]
  finish [--poweroff|--reboot|--no-poweroff]
  status | profile
  stage [get | set <pcba|pcba-pass|aging-pass|shipped>]
  led <off|busy|finish_wait|aging|pass|fail>`)
}
