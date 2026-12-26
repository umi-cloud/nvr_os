package factoryctl

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"factory-pc/internal/proto"
)

// FinishOptions 控制出货收尾动作与门禁模式。
type FinishOptions struct {
	Action          string // poweroff | reboot | none
	CheckPCAttached bool   // 仅 auto_finish 路径开启：持 finish.lock 后二次复查 pc-attached 让权给 PC
	SkipAgentStop   bool   // 由 factory-agent 进程内调用时置 true（留给 agent 刷出 HTTP 200 后优雅关闭）
}

// Finish 严格按规格书 5.2 节落实 10 步断电安全清理与优雅关闭流程：
// 1) 固定锁序 finish.lock -> qc.lock（冲突返退出码 11）
// 2) 只读前置硬门禁（vendor、stage==aging-pass、sn、挂载、无 override/skip、qc-pass.json 匹配 sn+boot_id 且无 qc-fail、只读安全核验、首次 cert-verify）
// 3) 锁定 A/B 槽位健康（bootctl / rauc）
// 4) 校验 /proc/<pid>/cmdline 停 qc-screen.pid 与 factory-ctl auto（绝不误杀父进程 factory-agent）
// 5) 断言 clean_paths 与 preserve_paths 零交集后清理业务脏数据与每机身份（绝不删 / 下产测二进制、绝不改 /etc/shadow）
// 6) 二次 cert-verify
// 7) 不可逆写 stage=shipped + fsync + 回读确认
// 8) 清扫产测证据、令牌与运行标记并复核零残留 + sync/fsync
// 9) 熄灭 LED；CLI 独立调用时先停 factory-agent 再执行 poweroff/reboot/none
func (c *Controller) Finish(ctx context.Context, opts FinishOptions) error {
	if c.Cfg == nil {
		return &ExitError{Code: ExitUsage, Msg: "board config not loaded"}
	}
	action := strings.TrimSpace(opts.Action)
	if action == "" {
		action = "poweroff"
	}
	switch action {
	case "poweroff", "reboot", "none":
	default:
		return &ExitError{Code: ExitUsage, Msg: fmt.Sprintf("invalid finish action: %q", action)}
	}

	// Step 1: 固定锁序 finish.lock -> qc.lock
	locks, err := AcquireFinishLocks(c.Paths)
	if err != nil {
		return err
	}
	defer locks.Release()

	if opts.CheckPCAttached && c.pcAttachedExists() {
		return ErrPCAttached
	}

	// Step 2: 只读前置硬门禁（零破坏操作）
	if c.Vendor == nil || !c.Vendor.Ready() {
		return fmt.Errorf("vendor storage not ready")
	}
	info, err := c.Vendor.ReadInfo(ctx)
	if err != nil {
		return err
	}
	if info.Stage != "aging-pass" {
		return fmt.Errorf("stage is %q, finish requires aging-pass", info.Stage)
	}
	sn := strings.TrimSpace(info.SN)
	if sn == "" {
		return fmt.Errorf("device SN is empty; refusing to finish")
	}
	if !c.isMounted(c.Paths.UserdataDir) {
		return fmt.Errorf("%s is not mounted", c.Paths.UserdataDir)
	}
	if c.Cfg.Finish.RequireVCacheMount && !c.isMounted(c.Paths.VCacheDir) {
		return fmt.Errorf("%s is not mounted", c.Paths.VCacheDir)
	}
	if c.Cfg.HasOverride {
		return fmt.Errorf("debug override %s is present; refusing to finish", c.Paths.OverrideFile())
	}
	if _, serr := os.Stat(c.Paths.OverrideFile()); serr == nil {
		return fmt.Errorf("debug override %s exists; refusing to finish", c.Paths.OverrideFile())
	}
	if len(c.Cfg.SkipItems) > 0 {
		return fmt.Errorf("skip_items is non-empty (%v); refusing to finish", c.Cfg.SkipItems)
	}

	// QC 硬门禁：校验 tmpfs qc-pass.json 匹配 sn + boot_id 且无 qc-fail
	if c.Cfg.Capabilities.RequireQC {
		if err := c.verifyQCGate(sn); err != nil {
			return err
		}
	}

	// 只读安全门禁（绝不改 /etc/shadow，保持 / 只读兼容）
	if c.Cfg.Finish.VerifyRootLocked {
		if err := c.verifyRootPasswordLocked(); err != nil {
			return err
		}
	}
	if c.Cfg.Finish.RequireSSHKeyOnly {
		if err := c.verifySSHKeyOnly(); err != nil {
			return err
		}
	}

	// 首次 cert-verify
	if c.Cfg.Capabilities.RequireCert {
		if _, err := c.CertVerify(ctx, sn); err != nil {
			return fmt.Errorf("pre-cleanup cert-verify failed for SN=%s: %w", sn, err)
		}
	}

	// Step 3: 锁定 A/B 槽位健康
	if err := c.markBootSlotGood(ctx); err != nil {
		return err
	}

	// Step 4: 校验 /proc/<pid>/cmdline 停在途产测子进程（绝不误杀父进程 factory-agent）
	c.stopFactoryChildProcesses()

	// Step 5: 断言 clean_paths 与 preserve_paths 零交集后清理业务脏数据与每机身份
	if err := c.validateCleanPreserveDisjoint(); err != nil {
		return err
	}
	if err := c.cleanConfiguredPaths(); err != nil {
		return err
	}
	if err := c.resetPerDeviceIdentity(ctx); err != nil {
		return err
	}

	// Step 6: 二次 cert-verify（确认清理未损伤证书与 OP-TEE 私钥）
	if c.Cfg.Capabilities.RequireCert {
		if _, err := c.CertVerify(ctx, sn); err != nil {
			return fmt.Errorf("post-cleanup cert-verify failed for SN=%s: %w", sn, err)
		}
	}

	// Step 7: 不可逆提交 stage=shipped + 原生 fsync + 回读确认
	if err := c.Vendor.WriteStage(ctx, "shipped"); err != nil {
		return fmt.Errorf("failed to commit stage=shipped: %w", err)
	}

	// Step 8: 清扫产测证据、令牌与运行标记 + 零残留复核 + sync/fsync
	if err := c.sweepAllFactoryArtifactsAndVerify(); err != nil {
		return err
	}

	// Step 9: 熄灭 LED；CLI 独立调用时先停 factory-agent 再执行电源动作
	c.setLED("off", true)

	if !opts.SkipAgentStop {
		c.stopAgentProcess(ctx)
		if action == "poweroff" || action == "reboot" {
			return c.execPowerAction(action)
		}
	}
	return nil
}

func (c *Controller) verifyQCGate(sn string) error {
	for _, failFile := range []string{
		c.Paths.QCFailFile(),
		filepath.Join(c.Paths.UserdataDir, ".factory-ctl-qc-fail"),
	} {
		if _, err := os.Stat(failFile); err == nil {
			return fmt.Errorf("QC failed (%s exists); refusing to finish", failFile)
		}
	}
	passRaw, err := os.ReadFile(c.Paths.QCPassFile())
	if err != nil {
		return fmt.Errorf("missing QC pass evidence (%s); refusing to finish", c.Paths.QCPassFile())
	}
	var passDoc proto.QCPassDoc
	if err := json.Unmarshal(passRaw, &passDoc); err != nil {
		return fmt.Errorf("invalid QC pass evidence (%s): %w", c.Paths.QCPassFile(), err)
	}
	curBootID := c.ReadBootID()
	if !strings.EqualFold(strings.TrimSpace(passDoc.Status), "PASS") {
		return fmt.Errorf("QC pass status=%q (expected PASS); refusing to finish", passDoc.Status)
	}
	if strings.TrimSpace(passDoc.SN) != sn {
		return fmt.Errorf("QC pass SN=%q does not match board SN=%q; refusing to finish", passDoc.SN, sn)
	}
	if curBootID != "" && strings.TrimSpace(passDoc.BootID) != curBootID {
		return fmt.Errorf("QC pass boot_id=%q does not match current boot_id=%q; refusing to finish", passDoc.BootID, curBootID)
	}
	return nil
}

// verifyRootPasswordLocked 只读校验 /etc/shadow 中 root 密码域以 ! 或 * 开头（拒绝 root:root 弱口令）。
func (c *Controller) verifyRootPasswordLocked() error {
	shadowPath := c.Paths.InRoot("/etc/shadow")
	f, err := os.Open(shadowPath)
	if err != nil {
		return fmt.Errorf("read %s for root lock check failed: %w", shadowPath, err)
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "root:") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 2 {
			return fmt.Errorf("malformed root entry in %s", shadowPath)
		}
		hash := fields[1]
		if !strings.HasPrefix(hash, "!") && !strings.HasPrefix(hash, "*") {
			return fmt.Errorf("security gate failed: root password in %s is NOT locked (must start with ! or *)", shadowPath)
		}
		return nil
	}
	return fmt.Errorf("security gate failed: root entry not found in %s", shadowPath)
}

// verifySSHKeyOnly 只读校验 /root/.ssh/authorized_keys 非空有效公钥，以及对应 OS 的 SSH 仅公钥配置。
func (c *Controller) verifySSHKeyOnly() error {
	authKeysPath := c.Paths.InRoot("/root/.ssh/authorized_keys")
	raw, err := os.ReadFile(authKeysPath)
	if err != nil {
		return fmt.Errorf("security gate failed: cannot read %s: %w", authKeysPath, err)
	}
	hasValidKey := false
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		fields := strings.Fields(t)
		if len(fields) >= 2 && isSSHPublicKeyType(fields[0]) {
			hasValidKey = true
			break
		}
	}
	if !hasValidKey {
		return fmt.Errorf("security gate failed: %s contains no valid SSH public key", authKeysPath)
	}

	switch c.Cfg.OSFamily {
	case "nvr-os":
		confPath := c.Paths.InRoot("/etc/ssh/sshd_config.d/10-key-only.conf")
		confRaw, cerr := os.ReadFile(confPath)
		if cerr != nil {
			return fmt.Errorf("security gate failed: missing %s: %w", confPath, cerr)
		}
		pwDisabled := false
		for _, line := range strings.Split(string(confRaw), "\n") {
			t := strings.TrimSpace(line)
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			fields := strings.Fields(t)
			if len(fields) >= 2 && strings.EqualFold(fields[0], "PasswordAuthentication") && strings.EqualFold(fields[1], "no") {
				pwDisabled = true
				break
			}
		}
		if !pwDisabled {
			return fmt.Errorf("security gate failed: %s does not disable PasswordAuthentication", confPath)
		}
	case "ipc-os":
		dropbearInit := c.Paths.InRoot("/etc/init.d/S50dropbear")
		initRaw, derr := os.ReadFile(dropbearInit)
		if derr != nil {
			return fmt.Errorf("security gate failed: missing %s: %w", dropbearInit, derr)
		}
		hasS, hasG := parseDropbearFlags(string(initRaw))
		// Buildroot/SysVinit 常见将参数外置至 /etc/default/dropbear（如 DROPBEAR_ARGS="-s -g -R"），存在时联合解析
		if defRaw, err := os.ReadFile(c.Paths.InRoot("/etc/default/dropbear")); err == nil {
			defS, defG := parseDropbearFlags(string(defRaw))
			hasS = hasS || defS
			hasG = hasG || defG
		}
		if !hasS || !hasG {
			return fmt.Errorf("security gate failed: %s (and /etc/default/dropbear) must enable dropbear with both -s and -g (got -s=%v -g=%v)", dropbearInit, hasS, hasG)
		}
	}
	return nil
}

func isSSHPublicKeyType(typ string) bool {
	switch typ {
	case "ssh-ed25519", "ssh-rsa", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521",
		"sk-ssh-ed25519@openssh.com", "sk-ecdsa-sha2-nistp256@openssh.com":
		return true
	}
	return false
}

// parseDropbearFlags 稳健解析 S50dropbear 启动参数（支持直接 dropbear 行、DROPBEAR_ARGS/OPTIONS 变量赋值、
// start-stop-daemon ... -- <flags>，同时排除 kill/killall/pkill 干扰行与选项值参数，兼容 -s -g 与 -sgR）。
func parseDropbearFlags(script string) (hasS, hasG bool) {
	// 需消费紧随其后的单个参数值的 dropbear 短参，防止把值（如 -K 30 / -P /var/...）误判为标志
	dropbearValOpt := map[rune]bool{
		'p': true, 'P': true, 'r': true, 'b': true, 'W': true,
		'K': true, 'I': true, 'T': true, 'c': true, 'G': true, 'd': true, 'u': true,
	}
	scanFlagTokens := func(tokens []string) {
		for i := 0; i < len(tokens); i++ {
			tok := tokens[i]
			if tok == "--" {
				break
			}
			if !strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "--") || len(tok) == 1 {
				continue
			}
			flags := tok[1:]
			skipNext := false
			for idx, r := range flags {
				if dropbearValOpt[r] {
					// 若带值短参位于本 token 末尾，则下一个 token 是它的参数值；否则本 token 剩余字符是值
					if idx == len(flags)-1 {
						skipNext = true
					}
					break
				}
				if r == 's' {
					hasS = true
				}
				if r == 'g' {
					hasG = true
				}
			}
			if skipNext {
				i++
			}
		}
	}

	for _, rawLine := range strings.Split(script, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// 剥离行内注释（引号外 #）
		line = stripShellComment(line)
		if line == "" {
			continue
		}
		// 检查变量赋值行：DROPBEAR_ARGS="-s -g -R" / OPTIONS="-sgR" / ARGS=...
		if val, ok := extractDropbearArgsAssignment(line); ok {
			scanFlagTokens(splitShellTokens(val))
			continue
		}
		// 命令段解析（按 ; / && / || 拆分）
		for _, seg := range splitShellSegments(line) {
			toks := splitShellTokens(seg)
			if len(toks) == 0 {
				continue
			}
			// 跳过前置环境变量赋值与 exec
			pos := 0
			for pos < len(toks) && (toks[pos] == "exec" || isEnvAssign(toks[pos])) {
				pos++
			}
			if pos >= len(toks) {
				continue
			}
			cmdBase := filepath.Base(toks[pos])
			switch cmdBase {
			case "kill", "killall", "pkill", "pidof", "pgrep", "rm", "echo", "printf":
				continue
			case "start-stop-daemon":
				// 仅在启停的是 dropbear 且非停止模式（无 -K / --stop）时解析 `--` 之后的 dropbear 参数
				isDropbear := false
				isStop := false
				dashDash := -1
				for i := pos + 1; i < len(toks); i++ {
					t := toks[i]
					if t == "--" {
						dashDash = i
						break
					}
					if t == "-K" || t == "--stop" {
						isStop = true
					}
					if strings.Contains(t, "dropbear") {
						isDropbear = true
					}
				}
				if isDropbear && !isStop && dashDash >= 0 && dashDash+1 < len(toks) {
					scanFlagTokens(toks[dashDash+1:])
				}
			default:
				if cmdBase == "dropbear" {
					scanFlagTokens(toks[pos+1:])
				}
			}
		}
	}
	return hasS, hasG
}

func stripShellComment(s string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#':
			if !inSingle && !inDouble && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return strings.TrimSpace(s)
}

func extractDropbearArgsAssignment(line string) (string, bool) {
	line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
	eq := strings.IndexByte(line, '=')
	if eq <= 0 {
		return "", false
	}
	name := strings.TrimSpace(line[:eq])
	if name == "" || strings.ContainsAny(name, " \t") {
		return "", false
	}
	upper := strings.ToUpper(name)
	isArgVar := upper == "OPTIONS" || upper == "ARGS" ||
		strings.HasPrefix(upper, "DROPBEAR_") && (strings.HasSuffix(upper, "_ARGS") || strings.HasSuffix(upper, "_OPTS") || strings.HasSuffix(upper, "_FLAGS"))
	if !isArgVar {
		return "", false
	}
	val := strings.TrimSpace(line[eq+1:])
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		val = val[1 : len(val)-1]
	}
	return val, true
}

func isEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		valid := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9' && i > 0) || c == '_'
		if !valid {
			return false
		}
	}
	return true
}

func splitShellSegments(s string) []string {
	var segs []string
	var cur strings.Builder
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
			cur.WriteByte(c)
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
			cur.WriteByte(c)
		case ';':
			if !inSingle && !inDouble {
				segs = append(segs, cur.String())
				cur.Reset()
				continue
			}
			cur.WriteByte(c)
		case '&', '|':
			if !inSingle && !inDouble && i+1 < len(s) && s[i+1] == c {
				segs = append(segs, cur.String())
				cur.Reset()
				i++
				continue
			}
			cur.WriteByte(c)
		default:
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 {
		segs = append(segs, cur.String())
	}
	return segs
}

func splitShellTokens(s string) []string {
	var toks []string
	var cur strings.Builder
	inSingle, inDouble := false, false
	inTok := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' && !inDouble:
			inSingle = !inSingle
			inTok = true
		case c == '"' && !inSingle:
			inDouble = !inDouble
			inTok = true
		case (c == ' ' || c == '\t') && !inSingle && !inDouble:
			if inTok {
				toks = append(toks, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteByte(c)
			inTok = true
		}
	}
	if inTok {
		toks = append(toks, cur.String())
	}
	return toks
}

func (c *Controller) markBootSlotGood(ctx context.Context) error {
	bootctlBin := c.BootctlBin
	if bootctlBin == "" {
		bootctlBin = c.Paths.InRoot("/usr/local/sbin/bootctl")
	}
	miscExists := false
	for _, cand := range []string{"/dev/disk/by-partlabel/misc", "/dev/block/by-name/misc"} {
		if _, merr := os.Stat(c.Paths.InRoot(cand)); merr == nil {
			miscExists = true
			break
		}
	}
	if st, err := os.Stat(bootctlBin); err == nil && !st.IsDir() && miscExists {
		slotOut, _, err := c.runner().Run(ctx, bootctlBin, "get-current")
		slot := strings.TrimSpace(slotOut)
		if err != nil || slot == "" {
			slot = "A"
		}
		if _, serr, err := c.runner().Run(ctx, bootctlBin, "set-state", slot, "good"); err != nil {
			return fmt.Errorf("bootctl set-state %s good failed: %w (%s)", slot, err, strings.TrimSpace(serr))
		}
		return nil
	}
	raucConf := c.Paths.InRoot("/etc/rauc/system.conf")
	if _, err := os.Stat(raucConf); err == nil {
		if _, serr, rerr := c.runner().Run(ctx, "rauc", "status", "mark-good"); rerr != nil {
			return fmt.Errorf("rauc status mark-good failed: %w (%s)", rerr, strings.TrimSpace(serr))
		}
	}
	return nil
}

func cmdlineTokens(raw []byte) []string {
	parts := strings.Split(string(raw), "\x00")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func cmdlineMatchesFactorySubcmd(raw []byte, binBase, subcmd string) bool {
	toks := cmdlineTokens(raw)
	if len(toks) == 0 {
		return false
	}
	if filepath.Base(toks[0]) != binBase {
		return false
	}
	if subcmd == "" {
		return true
	}
	for _, arg := range toks[1:] {
		if arg == subcmd {
			return true
		}
	}
	return false
}

func (c *Controller) stopFactoryChildProcesses() {
	stopByPIDFile := func(pidFile string, match func([]byte) bool) {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
		_ = os.Remove(pidFile)
		if perr != nil || pid <= 1 || isSelfOrAncestorPID(pid) {
			return
		}
		cmdline, cerr := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if cerr != nil || !match(cmdline) {
			return
		}
		_ = killProcess(pid, syscall.SIGTERM)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !processAlive(pid) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = killProcess(pid, syscall.SIGKILL)
	}
	stopByPIDFile(c.Paths.QCScreenPIDFile(), func(raw []byte) bool {
		return cmdlineMatchesFactorySubcmd(raw, "factory-qc", "")
	})
	stopByPIDFile(c.Paths.AutoPIDFile(), func(raw []byte) bool {
		return cmdlineMatchesFactorySubcmd(raw, "factory-ctl", "auto")
	})
}

func (c *Controller) stopAgentProcess(ctx context.Context) {
	if st, err := os.Stat("/run/systemd/system"); err == nil && st.IsDir() {
		out, _, err := c.runner().Run(ctx, "systemctl", "show", "-p", "MainPID", "--value", "factory-agent.service")
		if err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(out)); perr == nil && pid > 1 && !isSelfOrAncestorPID(pid) {
				_, _, _ = c.runner().Run(ctx, "systemctl", "stop", "factory-agent.service")
			}
		}
	}
	raw, err := os.ReadFile(c.Paths.AgentPIDFile())
	if err != nil {
		return
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
	_ = os.Remove(c.Paths.AgentPIDFile())
	if perr != nil || pid <= 1 || isSelfOrAncestorPID(pid) {
		return
	}
	cmdline, cerr := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if cerr == nil && cmdlineMatchesFactorySubcmd(cmdline, "factory-ctl", "agent") {
		_ = killProcess(pid, syscall.SIGTERM)
	}
}

func isSelfOrAncestorPID(target int) bool {
	if target <= 1 {
		return true
	}
	cur := os.Getpid()
	for depth := 0; depth < 32 && cur > 1; depth++ {
		if cur == target {
			return true
		}
		next := parentPIDOf(cur)
		if next <= 1 || next == cur {
			break
		}
		cur = next
	}
	return false
}

func parentPIDOf(pid int) int {
	if pid == os.Getpid() {
		return os.Getppid()
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(raw)
	idx := strings.LastIndex(s, ")")
	if idx < 0 || idx+2 >= len(s) {
		return 0
	}
	fields := strings.Fields(s[idx+2:])
	if len(fields) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(fields[1])
	return ppid
}

// validateCleanPreserveDisjoint 强断言 finish.clean_paths 与 finish.preserve_paths 零交集，
// 同时无条件内置保护证书/私钥/公钥/板型文件、产测二进制与 /etc/shadow。
func (c *Controller) validateCleanPreserveDisjoint() error {
	protected := append([]string(nil), c.Cfg.Finish.PreservePaths...)
	protected = append(protected,
		"/userdata/nvr/certs",
		"/userdata/nvr/secrets/pki",
		"/root/.ssh/authorized_keys",
		"/etc/nvr/board",
		"/usr/local/sbin/factory-ctl",
		"/etc/nvr/factory-board.yaml",
		"/etc/shadow",
		"/vcache/lost+found",
	)
	for _, rawClean := range c.Cfg.Finish.CleanPaths {
		cleanNorm := filepath.Clean(strings.TrimSpace(rawClean))
		if cleanNorm == "" || cleanNorm == "/" {
			return fmt.Errorf("unsafe clean_path %q", rawClean)
		}
		for _, rawPres := range protected {
			presNorm := filepath.Clean(strings.TrimSpace(rawPres))
			if presNorm == "" {
				continue
			}
			if pathsOverlap(cleanNorm, presNorm) {
				return fmt.Errorf("clean_path %q overlaps protected preserve_path %q; aborting finish", rawClean, rawPres)
			}
		}
	}
	return nil
}

func pathsOverlap(cleanPattern, preservePath string) bool {
	if cleanPattern == preservePath {
		return true
	}
	if strings.HasPrefix(preservePath, cleanPattern+"/") {
		return true
	}
	if strings.HasPrefix(cleanPattern, preservePath+"/") {
		return true
	}
	if strings.ContainsAny(cleanPattern, "*?[") {
		if matched, _ := filepath.Match(cleanPattern, preservePath); matched {
			return true
		}
		// 也检查 glob 匹配到 preservePath 的祖先目录
		cur := filepath.Dir(preservePath)
		for cur != "/" && cur != "." {
			if matched, _ := filepath.Match(cleanPattern, cur); matched {
				return true
			}
			cur = filepath.Dir(cur)
		}
	}
	return false
}

func (c *Controller) cleanConfiguredPaths() error {
	for _, raw := range c.Cfg.Finish.CleanPaths {
		resolved := c.Paths.ResolveConfiguredPath(strings.TrimSpace(raw))
		if strings.ContainsAny(resolved, "*?[") {
			matches, err := filepath.Glob(resolved)
			if err != nil {
				return fmt.Errorf("invalid clean_path glob %q: %w", raw, err)
			}
			for _, m := range matches {
				if err := removeCleanTarget(m); err != nil {
					return err
				}
			}
			continue
		}
		if err := removeCleanTarget(resolved); err != nil {
			return err
		}
	}
	return nil
}

// removeCleanTarget 对目录仅清空含隐藏文件的全部子项、保留目录自身且严禁触碰 lost+found；对文件直接删除。
func removeCleanTarget(target string) error {
	info, err := os.Lstat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat clean target %s: %w", target, err)
	}
	if !info.IsDir() {
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", target, err)
		}
		return nil
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return fmt.Errorf("readdir %s: %w", target, err)
	}
	for _, entry := range entries {
		if entry.Name() == "lost+found" {
			continue
		}
		child := filepath.Join(target, entry.Name())
		if err := os.RemoveAll(child); err != nil {
			return fmt.Errorf("remove %s: %w", child, err)
		}
	}
	return nil
}

func (c *Controller) resetPerDeviceIdentity(ctx context.Context) error {
	if c.Cfg.Finish.ResetMachineID {
		midPath := c.Paths.InRoot("/etc/machine-id")
		if info, err := os.Stat(midPath); err == nil {
			origMode := info.Mode().Perm()
			if werr := os.WriteFile(midPath, nil, origMode); werr != nil && !isReadOnlyFSError(werr) {
				// /etc/machine-id 默认权限 0444，非 root/无 DAC_OVERRIDE 场景先临时放宽权限再恢复
				if cerr := os.Chmod(midPath, 0o644); cerr == nil {
					werr = os.WriteFile(midPath, nil, 0o644)
					_ = os.Chmod(midPath, origMode)
				}
				if werr != nil && !isReadOnlyFSError(werr) {
					return fmt.Errorf("clear %s: %w", midPath, werr)
				}
			}
		}
	}
	if c.Cfg.Finish.CleanSSHHostKeys {
		sshMatches, _ := filepath.Glob(c.Paths.InRoot("/etc/ssh/ssh_host_*"))
		for _, m := range sshMatches {
			if err := os.Remove(m); err != nil && !os.IsNotExist(err) && !isReadOnlyFSError(err) {
				return fmt.Errorf("remove ssh host key %s: %w", m, err)
			}
		}
		dbMatches, _ := filepath.Glob(filepath.Join(c.Paths.UserdataDir, "etc", "dropbear", "dropbear_*_host_key"))
		for _, m := range dbMatches {
			if err := os.Remove(m); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove dropbear host key %s: %w", m, err)
			}
		}
	}
	if c.Cfg.Finish.VacuumJournal {
		_, _, _ = c.runner().Run(ctx, "journalctl", "--rotate")
		_, _, _ = c.runner().Run(ctx, "journalctl", "--vacuum-time=1s")
	}
	return nil
}

func (c *Controller) sweepAllFactoryArtifactsAndVerify() error {
	// 1. 删除持久化产测证据与令牌
	persistGlobs := []string{
		filepath.Join(c.Paths.UserdataDir, ".factory-ctl-*"),
		filepath.Join(c.Paths.VCacheDir, ".factory-ctl-*"),
	}
	for _, pat := range persistGlobs {
		matches, _ := filepath.Glob(pat)
		for _, m := range matches {
			if err := os.RemoveAll(m); err != nil {
				return fmt.Errorf("remove factory artifact %s: %w", m, err)
			}
		}
	}
	for _, tok := range []string{c.Paths.TokenFile(), c.Paths.FactoryTokenEtc()} {
		if err := os.Remove(tok); err != nil && !os.IsNotExist(err) && !isReadOnlyFSError(err) {
			return fmt.Errorf("remove factory token %s: %w", tok, err)
		}
	}

	// 2. 删除 /run/factory-ctl 运行态文件
	runFiles := []string{
		c.Paths.OverrideFile(),
		c.Paths.QCPassFile(),
		c.Paths.QCReportFile(),
		c.Paths.AgingProgressFile(),
		c.Paths.AgingRunJSONFile(),
		c.Paths.ResultsFile(),
		c.Paths.SummaryFile(),
		c.Paths.ScreenFile(),
		c.Paths.PCAttachedFile(),
		c.Paths.AgentEnabledFile(),
		c.Paths.ActiveFile(),
	}
	for _, rf := range runFiles {
		_ = os.Remove(rf)
	}

	// 3. 零残留复核
	for _, pat := range persistGlobs {
		if rem, _ := filepath.Glob(pat); len(rem) > 0 {
			return fmt.Errorf("factory residuals remain after sweep: %v", rem)
		}
	}
	for _, tok := range []string{c.Paths.TokenFile(), c.Paths.FactoryTokenEtc()} {
		if _, err := os.Stat(tok); err == nil {
			return fmt.Errorf("factory token residual still exists: %s", tok)
		}
	}

	SyncFS()
	_ = FsyncPath(c.Paths.UserdataDir)
	if _, err := os.Stat(c.Paths.VCacheDir); err == nil {
		_ = FsyncPath(c.Paths.VCacheDir)
	}
	return nil
}
