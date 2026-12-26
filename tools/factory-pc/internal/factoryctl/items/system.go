package items

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var reNPUResult = regexp.MustCompile(`(?i)(\d+)\s+runs\s+identical(?:\s*\([^)]*\))?,\s*hash\s+([0-9a-f]+)`)

func (e *Env) runBoard() Result {
	gotBoard, err := e.readTrimmed(e.BoardFile)
	if err != nil || gotBoard == "" {
		return Result{Pass: false, Msg: "cannot read " + e.BoardFile}
	}
	if gotBoard != e.Spec.Board {
		return Result{Pass: false, Msg: fmt.Sprintf("board mismatch: file=%q config=%q", gotBoard, e.Spec.Board)}
	}

	patterns := e.Spec.PMICCompatiblePatterns
	if len(patterns) == 0 {
		return Result{Pass: true, Msg: gotBoard}
	}
	dtRoot := e.sysPath("/proc/device-tree")
	if resolved, rerr := filepath.EvalSymlinks(dtRoot); rerr == nil && resolved != "" {
		dtRoot = resolved
	} else {
		fallback := e.sysPath("/sys/firmware/devicetree/base")
		if resolvedFB, ferr := filepath.EvalSymlinks(fallback); ferr == nil && resolvedFB != "" {
			dtRoot = resolvedFB
		} else {
			dtRoot = fallback
		}
	}
	wantPatterns := make(map[string]string, len(patterns))
	for _, p := range patterns {
		if lp := strings.ToLower(strings.TrimSpace(p)); lp != "" {
			wantPatterns[lp] = p
		}
	}
	matchedPattern := ""
	_ = filepath.WalkDir(dtRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || matchedPattern != "" {
			return nil
		}
		if d.IsDir() {
			if stRaw, serr := e.readFile(filepath.Join(path, "status")); serr == nil {
				st := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(string(stRaw), "\x00", "")))
				if st == "disabled" {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if d.Name() != "compatible" {
			return nil
		}
		raw, rerr := e.readFile(path)
		if rerr != nil {
			return nil
		}
		for _, tok := range strings.Split(string(raw), "\x00") {
			lt := strings.ToLower(strings.TrimSpace(tok))
			if orig, ok := wantPatterns[lt]; ok {
				matchedPattern = orig
				return filepath.SkipAll
			}
		}
		return nil
	})
	if matchedPattern == "" {
		return Result{Pass: false, Msg: fmt.Sprintf("no PMIC node matching %v in device-tree", patterns)}
	}
	return Result{Pass: true, Msg: fmt.Sprintf("%s (pmic=%s)", gotBoard, matchedPattern)}
}

func (e *Env) runDDR(ctx context.Context) Result {
	raw, err := e.readTrimmed(e.sysPath("/proc/meminfo"))
	if err != nil {
		return Result{Pass: false, Msg: "cannot read /proc/meminfo"}
	}
	memMB := 0
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, perr := strconv.Atoi(fields[1]); perr == nil && kb > 0 {
					memMB = kb / 1024
				}
			}
			break
		}
	}
	if memMB <= 0 {
		return Result{Pass: false, Msg: "MemTotal unreadable"}
	}
	if e.Spec.DDRMinMB > 0 && memMB < e.Spec.DDRMinMB {
		return Result{Pass: false, Msg: fmt.Sprintf("size %dMB < %dMB", memMB, e.Spec.DDRMinMB)}
	}
	if e.Spec.DDRTestMB <= 0 {
		return Result{Pass: true, Msg: fmt.Sprintf("%dMB (memtester in aging)", memMB)}
	}
	loops := e.Spec.DDRTestLoops
	if loops <= 0 {
		loops = 1
	}
	out, serr, err := e.runner().Run(ctx, "memtester", fmt.Sprintf("%dM", e.Spec.DDRTestMB), strconv.Itoa(loops))
	if err != nil || strings.Contains(out+serr, "FAILURE") {
		return Result{Pass: false, Msg: fmt.Sprintf("memtester failed (%dMB)", memMB)}
	}
	return Result{Pass: true, Msg: fmt.Sprintf("%dMB, memtester %dM x%d ok", memMB, e.Spec.DDRTestMB, loops)}
}

func (e *Env) runRTC(ctx context.Context, qcMode bool) Result {
	if !e.Spec.HasRTCBattery && e.Spec.RTC == nil {
		return Result{Pass: true, Msg: "no battery-backed RTC configured (optional)"}
	}
	dev := "rtc0"
	var drivers []string
	var minEpoch int64 = 1767225600
	tickWait := 2
	if e.Spec.RTC != nil {
		if strings.TrimSpace(e.Spec.RTC.Dev) != "" {
			dev = strings.TrimSpace(e.Spec.RTC.Dev)
		}
		drivers = e.Spec.RTC.Drivers
		if e.Spec.RTC.MinEpoch > 0 {
			minEpoch = e.Spec.RTC.MinEpoch
		}
		if e.Spec.RTC.TickWaitSec > 0 {
			tickWait = e.Spec.RTC.TickWaitSec
		}
	}

	rtcDir := e.sysPath(filepath.Join("/sys/class/rtc", dev))
	if _, err := os.Stat(rtcDir); err != nil {
		return Result{Pass: false, Msg: "no " + dev}
	}
	nameRaw, err := e.readTrimmed(filepath.Join(rtcDir, "name"))
	if err != nil || nameRaw == "" {
		return Result{Pass: false, Msg: dev + " name unreadable"}
	}
	name := strings.Fields(nameRaw)[0]
	if len(drivers) > 0 {
		matched := false
		for _, drv := range drivers {
			if strings.Contains(strings.ToLower(name), strings.ToLower(strings.TrimSpace(drv))) {
				matched = true
				break
			}
		}
		if !matched {
			return Result{Pass: false, Msg: fmt.Sprintf("%s is %s, expected one of %v", dev, name, drivers)}
		}
	}

	// QC 模式优先校验 cmd_boot 在校时前采样的 rtc-boot-epoch >= min_epoch，防上位机校时绕过死电池
	if qcMode {
		bootEpFile := filepath.Join(e.RunDir, "rtc-boot-epoch")
		if raw, rerr := e.readTrimmed(bootEpFile); rerr == nil && raw != "" {
			if bootEp, perr := strconv.ParseInt(raw, 10, 64); perr == nil && bootEp < minEpoch {
				return Result{Pass: false, Msg: fmt.Sprintf("%s lost time at boot (boot_epoch=%d < %d, check battery)", name, bootEp, minEpoch)}
			}
		}
	} else {
		if _, serr, err := e.runner().Run(ctx, "hwclock", "--systohc"); err != nil {
			return Result{Pass: false, Msg: fmt.Sprintf("%s hwclock write failed: %s", name, nonEmptyOr(strings.TrimSpace(serr), err.Error()))}
		}
	}

	aRaw, err := e.readTrimmed(filepath.Join(rtcDir, "since_epoch"))
	if err != nil {
		return Result{Pass: false, Msg: name + " since_epoch unreadable"}
	}
	aEp, err := strconv.ParseInt(aRaw, 10, 64)
	if err != nil {
		return Result{Pass: false, Msg: name + " invalid since_epoch: " + aRaw}
	}
	if qcMode && aEp < minEpoch {
		return Result{Pass: false, Msg: fmt.Sprintf("%s lost time (epoch=%d < %d, check battery)", name, aEp, minEpoch)}
	}

	if err := e.sleep(ctx, time.Duration(tickWait)*time.Second); err != nil {
		return Result{Pass: false, Msg: name + " tick wait interrupted"}
	}
	bRaw, err := e.readTrimmed(filepath.Join(rtcDir, "since_epoch"))
	if err != nil {
		return Result{Pass: false, Msg: name + " second since_epoch unreadable"}
	}
	bEp, err := strconv.ParseInt(bRaw, 10, 64)
	if err != nil {
		return Result{Pass: false, Msg: name + " invalid second since_epoch"}
	}
	delta := bEp - aEp
	if delta < 1 || delta > int64(tickWait+2) {
		return Result{Pass: false, Msg: fmt.Sprintf("%s not ticking (delta=%ds in %ds)", name, delta, tickWait)}
	}
	if !qcMode {
		diff := e.now().Unix() - bEp
		if diff < 0 {
			diff = -diff
		}
		if diff > 3 {
			return Result{Pass: false, Msg: fmt.Sprintf("%s read-back off by %ds", name, diff)}
		}
		return Result{Pass: true, Msg: fmt.Sprintf("%s write/read ok, ticking (+%ds/%ds)", name, delta, tickWait)}
	}
	return Result{Pass: true, Msg: fmt.Sprintf("%s %s ticking (+%ds/%ds)", name, time.Unix(bEp, 0).UTC().Format(time.RFC3339), delta, tickWait)}
}

// MaxTempC 读取全部有效 thermal_zone 最高温度（摄氏度），自动剔除 THERMAL_TEMP_INVALID(-274000) 及 <=0/>200000 异常值。
func (e *Env) MaxTempC() (int, error) {
	paths, _ := filepath.Glob(e.sysPath("/sys/class/thermal/thermal_zone*/temp"))
	sort.Strings(paths)
	found := false
	maxMC := 0
	for _, p := range paths {
		raw, err := e.readTrimmed(p)
		if err != nil {
			continue
		}
		v, err := strconv.Atoi(raw)
		if err != nil {
			continue
		}
		if v <= 0 || v > 200000 {
			continue
		}
		if !found || v > maxMC {
			maxMC = v
			found = true
		}
	}
	if !found {
		return 0, fmt.Errorf("thermal sensor unreadable or all zones invalid")
	}
	return maxMC / 1000, nil
}

// runThermal 遍历全部 thermal_zone 与全部 /sys/devices/system/cpu/cpufreq/policy*（覆盖大小核集群），
// 测试结束保证恢复原 governor。
func (e *Env) runThermal(ctx context.Context, tempOnly bool) Result {
	temp, err := e.MaxTempC()
	if err != nil {
		return Result{Pass: false, Msg: err.Error()}
	}
	limit := e.Spec.ThermalMaxC
	if limit <= 0 {
		limit = 80
	}
	if temp >= limit {
		return Result{Pass: false, Msg: fmt.Sprintf("temp %dC >= %dC", temp, limit)}
	}
	if tempOnly {
		return Result{Pass: true, Msg: fmt.Sprintf("SoC %dC (< %dC)", temp, limit)}
	}

	policies, _ := filepath.Glob(e.sysPath("/sys/devices/system/cpu/cpufreq/policy*"))
	sort.Strings(policies)
	if len(policies) == 0 {
		return Result{Pass: false, Msg: "no cpufreq policy found"}
	}

	origGovs := make(map[string]string, len(policies))
	defer func() {
		for p, gov := range origGovs {
			_ = e.writeFile(filepath.Join(p, "scaling_governor"), []byte(gov+"\n"), 0o644)
		}
	}()

	for _, p := range policies {
		gov, rerr := e.readTrimmed(filepath.Join(p, "scaling_governor"))
		if rerr != nil || gov == "" {
			return Result{Pass: false, Msg: filepath.Base(p) + " scaling_governor unreadable"}
		}
		origGovs[p] = gov
		if werr := e.writeFile(filepath.Join(p, "scaling_governor"), []byte("performance\n"), 0o644); werr != nil {
			return Result{Pass: false, Msg: filepath.Base(p) + " failed to set performance governor"}
		}
	}
	if err := e.sleep(ctx, time.Second); err != nil {
		return Result{Pass: false, Msg: "thermal cpufreq wait interrupted"}
	}

	summaries := make([]string, 0, len(policies))
	for _, p := range policies {
		curRaw, _ := e.readTrimmed(filepath.Join(p, "scaling_cur_freq"))
		capRaw, _ := e.readTrimmed(filepath.Join(p, "scaling_max_freq"))
		topRaw, _ := e.readTrimmed(filepath.Join(p, "cpuinfo_max_freq"))
		cur, err1 := strconv.Atoi(curRaw)
		capF, err2 := strconv.Atoi(capRaw)
		top, err3 := strconv.Atoi(topRaw)
		if err1 != nil || err2 != nil || err3 != nil || cur <= 0 || capF <= 0 || top <= 0 {
			return Result{Pass: false, Msg: fmt.Sprintf("%s invalid cpufreq values (cur=%q cap=%q top=%q)", filepath.Base(p), curRaw, capRaw, topRaw)}
		}
		if cur != capF {
			return Result{Pass: false, Msg: fmt.Sprintf("%s at %dMHz, allowed %dMHz", filepath.Base(p), cur/1000, capF/1000)}
		}
		note := ""
		if capF < top {
			note = fmt.Sprintf("(capped/%dMHz)", top/1000)
		}
		summaries = append(summaries, fmt.Sprintf("%s=%dMHz%s", filepath.Base(p), cur/1000, note))
	}
	return Result{Pass: true, Msg: fmt.Sprintf("%dC, %s", temp, strings.Join(summaries, " "))}
}

func (e *Env) runTEE(ctx context.Context) Result {
	teeDev := e.sysPath("/dev/tee0")
	info, err := os.Stat(teeDev)
	if err != nil || !isCharDev(info) {
		return Result{Pass: false, Msg: "/dev/tee0 missing"}
	}
	secDev := e.sysPath("/dev/block/by-name/security")
	if sinfo, serr := os.Stat(secDev); serr == nil {
		if !isBlockDev(sinfo) {
			return Result{Pass: false, Msg: "security partition is not a block device"}
		}
	} else if e.Spec.RequireTEE {
		return Result{Pass: false, Msg: "security partition missing"}
	}

	sealBin := e.sysPath("/usr/bin/nvr-tee-seal")
	if _, err := os.Stat(sealBin); err != nil {
		return Result{Pass: false, Msg: "/usr/bin/nvr-tee-seal missing"}
	}

	const payload = "factory-tee-check-0123456789abcdef"

	// 通过子进程管道完成 nvr-tee-seal seal -> unseal 闭环
	sealed, serr, err := e.runWithStdin(ctx, payload, sealBin, "seal")
	if err != nil || len(sealed) == 0 {
		return Result{Pass: false, Msg: "nvr-tee-seal seal failed: " + nonEmptyOr(strings.TrimSpace(serr), errString(err))}
	}
	got, userr, err := e.runWithStdin(ctx, sealed, sealBin, "unseal")
	if err != nil {
		return Result{Pass: false, Msg: "nvr-tee-seal unseal failed: " + nonEmptyOr(strings.TrimSpace(userr), errString(err))}
	}
	if got != payload {
		return Result{Pass: false, Msg: "nvr-tee-seal unseal payload mismatch"}
	}
	return Result{Pass: true, Msg: "OP-TEE + nvr-tee-seal ok"}
}

func validateNPUOutput(line string) error {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return fmt.Errorf("npu-check produced empty output")
	}
	if strings.Contains(strings.ToLower(trimmed), "nan") {
		return fmt.Errorf("npu-check invalid output (contains nan): %s", trimmed)
	}
	m := reNPUResult.FindStringSubmatch(trimmed)
	if len(m) != 3 {
		return fmt.Errorf("npu-check unexpected output (missing runs/hash): %s", trimmed)
	}
	runs, err := strconv.Atoi(m[1])
	if err != nil || runs < 1 {
		return fmt.Errorf("npu-check invalid runs=%q (need >=1): %s", m[1], trimmed)
	}
	if strings.Trim(strings.ToLower(m[2]), "0") == "" {
		return fmt.Errorf("npu-check output hash is all-zero: %s", trimmed)
	}
	return nil
}

func (e *Env) runNPU(ctx context.Context) Result {
	if e.Spec.NPU == nil || strings.TrimSpace(e.Spec.NPU.Bin) == "" || strings.TrimSpace(e.Spec.NPU.Model) == "" {
		return Result{Pass: false, Msg: "npu binary or model not configured"}
	}
	bin := e.sysPath(e.Spec.NPU.Bin)
	model := e.sysPath(e.Spec.NPU.Model)
	if _, err := os.Stat(bin); err != nil {
		return Result{Pass: false, Msg: "npu-check missing: " + e.Spec.NPU.Bin}
	}
	if _, err := os.Stat(model); err != nil {
		return Result{Pass: false, Msg: "npu model missing: " + e.Spec.NPU.Model}
	}
	loops := e.Spec.NPU.Loops
	if loops <= 0 {
		loops = 10
	}
	cores := e.Spec.NPU.CoreCount
	var out, serr string
	var err error
	if cores <= 1 {
		// 位置参数 loops 同时兼容新版 npu-check.c 与板上既有单核 npu-check 二进制
		out, serr, err = e.runner().Run(ctx, bin, model, strconv.Itoa(loops))
	} else {
		// 多核 NPU（RK3576=2 / RK3588=3）：通过 --cores N 单进程全核轮测并跨核校验输出哈希一致
		out, serr, err = e.runner().Run(ctx, bin, model, "--loops", strconv.Itoa(loops), "--cores", strconv.Itoa(cores))
	}
	line := lastLine(out)
	if err != nil {
		return Result{Pass: false, Msg: nonEmptyOr(line, strings.TrimSpace(serr), err.Error())}
	}
	if verr := validateNPUOutput(line); verr != nil {
		return Result{Pass: false, Msg: verr.Error()}
	}
	return Result{Pass: true, Msg: line}
}

// runWatchdog 优先校验 /sys/class/watchdog/watchdog0/state == "active"；
// 若内核未开启 CONFIG_WATCHDOG_SYSFS（state 文件 ENOENT），自动回退扫描 /proc/1/fd 与 /proc/[0-9]*/fd 验证进程真实持有 /dev/watchdog*。
func (e *Env) runWatchdog() Result {
	if e.Spec.Watchdog == nil {
		return Result{Pass: true, Msg: "watchdog not configured (optional)"}
	}
	devNode := ""
	for _, cand := range []string{"/dev/watchdog0", "/dev/watchdog"} {
		if info, err := os.Stat(e.sysPath(cand)); err == nil && isCharDev(info) {
			devNode = cand
			break
		}
	}
	if devNode == "" {
		return Result{Pass: false, Msg: "no /dev/watchdog0 or /dev/watchdog"}
	}

	statePath := strings.TrimSpace(e.Spec.Watchdog.SysfsState)
	if statePath == "" {
		statePath = "/sys/class/watchdog/watchdog0/state"
	}
	stateVal, err := e.readTrimmed(e.sysPath(statePath))
	if err == nil {
		if e.Spec.Watchdog.ExpectActive && stateVal != "active" {
			return Result{Pass: false, Msg: fmt.Sprintf("watchdog0 state=%q, expected active", stateVal)}
		}
		return Result{Pass: true, Msg: fmt.Sprintf("watchdog0 state=%s", stateVal)}
	}
	if !os.IsNotExist(err) {
		return Result{Pass: false, Msg: fmt.Sprintf("cannot read %s: %v", statePath, err)}
	}

	// CONFIG_WATCHDOG_SYSFS 未开启：通过 /proc/<pid>/fd 软链真实校验喂狗进程已打开 /dev/watchdog*
	holderPID, holderTarget := e.findWatchdogFDHolder()
	if holderPID > 0 {
		return Result{Pass: true, Msg: fmt.Sprintf("watchdog active (pid %d holds %s)", holderPID, holderTarget)}
	}
	if e.Spec.Watchdog.ExpectActive {
		return Result{Pass: false, Msg: fmt.Sprintf("%s present but sysfs state missing and no process holds /dev/watchdog*", devNode)}
	}
	return Result{Pass: true, Msg: fmt.Sprintf("%s present (no active holder, expect_active=false)", devNode)}
}

func (e *Env) findWatchdogFDHolder() (int, string) {
	procDir := e.sysPath("/proc")
	checkPID := func(pid int) (string, bool) {
		fdDir := filepath.Join(procDir, strconv.Itoa(pid), "fd")
		entries, err := os.ReadDir(fdDir)
		if err != nil {
			return "", false
		}
		for _, ent := range entries {
			target, rerr := os.Readlink(filepath.Join(fdDir, ent.Name()))
			if rerr != nil {
				continue
			}
			clean := filepath.Clean(target)
			if clean == "/dev/watchdog0" || clean == "/dev/watchdog" ||
				strings.HasSuffix(clean, "/dev/watchdog0") || strings.HasSuffix(clean, "/dev/watchdog") {
				return target, true
			}
		}
		return "", false
	}

	// 优先检查 PID 1（systemd RuntimeWatchdog / Buildroot init）
	if target, ok := checkPID(1); ok {
		return 1, target
	}
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return 0, ""
	}
	pids := make([]int, 0, len(entries))
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		pid, perr := strconv.Atoi(ent.Name())
		if perr == nil && pid > 1 {
			pids = append(pids, pid)
		}
	}
	sort.Ints(pids)
	for _, pid := range pids {
		if target, ok := checkPID(pid); ok {
			return pid, target
		}
	}
	return 0, ""
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func lastLine(s string) string {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(s), "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			return t
		}
	}
	return ""
}
