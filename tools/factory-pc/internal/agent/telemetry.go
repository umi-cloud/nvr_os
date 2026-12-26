package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"factory-pc/internal/proto"
)

const (
	DefaultAgingProgressFile = "/run/factory-ctl/aging-progress.json"
	DefaultQCReportFile      = "/run/factory-ctl/qc.json"
	DefaultQCPassFile        = "/userdata/.factory-ctl-qc-pass"
	DefaultQCFailFile        = "/userdata/.factory-ctl-qc-fail"
	DefaultAutoLogFile       = "/run/factory-ctl/auto.log"
	DefaultAgentLogFile      = "/run/factory-ctl/agent.log"
	maxRecentLogLines        = 30
	maxRecentLogBytes        = 4096
)

var (
	reEthtoolSpeed = regexp.MustCompile(`(?i)Speed:\s*(\d+)\s*(Mb/s|Gb/s)`)
)

// collectDeviceInfo 读取主板基础硬件与系统状态（内核、固件版本、槽位、运行时间、温度、内存、真实网卡 MAC）。
func (s *Server) collectDeviceInfo(ctx context.Context) proto.DeviceInfo {
	info := proto.DeviceInfo{
		Kernel:     s.readTrimmed("/proc/sys/kernel/osrelease"),
		ChipSerial: s.readTrimmed(DefaultDTSerialFile), // 仅作硬件芯片序号展示，绝不参与出厂 SN/拒启判断
	}
	info.FWVersion = s.parseFWVersion()
	info.Slot = parseSlotFromCmdline(s.readTrimmed("/proc/cmdline"))
	info.UptimeS = parseUptimeSeconds(s.readTrimmed("/proc/uptime"))
	info.MemTotalMB = parseMemTotalMB(s.readTrimmed("/proc/meminfo"))
	info.TempC = s.readMaxTempC()
	info.MACs, info.NICLinks = s.readRealNICs(ctx)
	return info
}

func (s *Server) markPCAttached() {
	if s.pcAttachedFile == "" {
		return
	}
	s.pcAttachedMu.Lock()
	defer s.pcAttachedMu.Unlock()
	_ = os.MkdirAll(filepath.Dir(s.pcAttachedFile), 0o755)
	_ = os.WriteFile(s.pcAttachedFile, []byte("1\n"), 0o644)
}

func (s *Server) parseFWVersion() string {
	for _, line := range strings.Split(s.readTrimmed("/etc/os-release"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "FW_VERSION=") {
			return strings.Trim(strings.TrimPrefix(line, "FW_VERSION="), `"'`)
		}
	}
	return s.readTrimmed("/etc/nvr/version")
}

func parseSlotFromCmdline(cmdline string) string {
	for _, field := range strings.Fields(cmdline) {
		for _, pfx := range []string{"android_slotsufix=", "android_slotsuffix=", "rauc.slot="} {
			if strings.HasPrefix(field, pfx) {
				v := strings.TrimPrefix(field, pfx)
				v = strings.TrimPrefix(v, "_")
				return strings.ToLower(strings.TrimSpace(v))
			}
		}
	}
	return ""
}

func parseUptimeSeconds(raw string) int64 {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return 0
	}
	f, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || f < 0 {
		return 0
	}
	return int64(f)
}

func parseMemTotalMB(meminfo string) int {
	for _, line := range strings.Split(meminfo, "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.Atoi(fields[1]); err == nil && kb > 0 {
					return kb / 1024
				}
			}
		}
	}
	return 0
}

func (s *Server) readMaxTempC() int {
	paths, _ := filepath.Glob("/sys/class/thermal/thermal_zone*/temp")
	maxMC := 0
	found := false
	for _, p := range paths {
		raw := s.readTrimmed(p)
		v, err := strconv.Atoi(raw)
		if err != nil {
			continue
		}
		if !found || v > maxMC {
			maxMC = v
			found = true
		}
	}
	if !found {
		return 0
	}
	return maxMC / 1000
}

func (s *Server) readRealNICs(ctx context.Context) ([]string, []proto.NICLinkInfo) {
	entries, _ := filepath.Glob("/sys/class/net/*")
	sort.Strings(entries)
	var macs []string
	var links []proto.NICLinkInfo
	var dmesgCache string
	var dmesgLoaded bool
	for _, dev := range entries {
		name := filepath.Base(dev)
		if name == "lo" || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "sit") {
			continue
		}
		// 仅读取带 device 节点或有效非零 MAC 的真实网卡
		if _, err := filepath.EvalSymlinks(filepath.Join(dev, "device")); err != nil {
			continue
		}
		mac := strings.ToLower(s.readTrimmed(filepath.Join(dev, "address")))
		if mac != "" && mac != "00:00:00:00:00:00" {
			macs = append(macs, fmt.Sprintf("%s=%s", name, mac))
		}
		carrier := s.readTrimmed(filepath.Join(dev, "carrier")) == "1"
		speed := s.readNICSpeed(ctx, name, filepath.Join(dev, "speed"), carrier, &dmesgCache, &dmesgLoaded)
		links = append(links, proto.NICLinkInfo{
			Name:      name,
			MAC:       mac,
			Carrier:   carrier,
			SpeedMbps: speed,
			IPv4:      ifaceIPv4(name),
		})
	}
	return macs, links
}

func (s *Server) readNICSpeed(ctx context.Context, name, speedPath string, carrier bool, dmesgCache *string, dmesgLoaded *bool) int {
	raw, err := s.readFile(speedPath)
	if err == nil {
		if sp, perr := strconv.Atoi(strings.TrimSpace(strings.ReplaceAll(string(raw), "\x00", ""))); perr == nil && sp > 0 {
			return sp
		}
	}
	if !carrier || s.exec == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// RV1126B stmmac 等驱动读 sysfs speed 返回 EINVAL/-1 时，优先 ethtool 兜底，其次查 dmesg 链路日志
	ethCtx, cancelEth := context.WithTimeout(ctx, 2*time.Second)
	ethOut, _, ethErr := s.exec.Run(ethCtx, "ethtool", name)
	cancelEth()
	if ethErr == nil {
		if sp := parseEthtoolSpeedMbps(ethOut); sp > 0 {
			return sp
		}
	}
	if dmesgLoaded != nil && !*dmesgLoaded {
		dmCtx, cancelDM := context.WithTimeout(ctx, 2*time.Second)
		dmOut, _, dmErr := s.exec.Run(dmCtx, "dmesg")
		cancelDM()
		if dmErr == nil {
			*dmesgCache = dmOut
		}
		*dmesgLoaded = true
	}
	if dmesgCache != nil && *dmesgCache != "" {
		if sp := parseDmesgLinkSpeedMbps(*dmesgCache, name); sp > 0 {
			return sp
		}
	}
	return 0
}

func parseEthtoolSpeedMbps(out string) int {
	m := reEthtoolSpeed.FindStringSubmatch(out)
	if len(m) != 3 {
		return 0
	}
	v, err := strconv.Atoi(m[1])
	if err != nil || v <= 0 {
		return 0
	}
	if strings.EqualFold(m[2], "Gb/s") {
		return v * 1000
	}
	return v
}

func parseDmesgLinkSpeedMbps(dmesgOut, ifname string) int {
	re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(ifname) + `:\s+Link is Up\s*-\s*(\d+)\s*(G|M)bps`)
	matches := re.FindAllStringSubmatch(dmesgOut, -1)
	if len(matches) == 0 {
		return 0
	}
	last := matches[len(matches)-1]
	v, err := strconv.Atoi(last[1])
	if err != nil || v <= 0 {
		return 0
	}
	if strings.EqualFold(last[2], "G") {
		return v * 1000
	}
	return v
}

// collectQCStatus 读取统一整机快检报告 /run/factory-ctl/qc.json 与持久化通过凭证 /userdata/.factory-ctl-qc-pass，
// 核验 status == "PASS" 与当前设备 SN 一致；文件不存在时返回安全空态。
func (s *Server) collectQCStatus(sn string) proto.QCStatus {
	var out proto.QCStatus

	if raw := s.readTrimmed(DefaultQCReportFile); raw != "" {
		var rep struct {
			State     string         `json:"state"`
			ElapsedMs int64          `json:"elapsed_ms"`
			UpdatedAt string         `json:"updated_at"`
			Items     []proto.QCItem `json:"items"`
		}
		if err := json.Unmarshal([]byte(raw), &rep); err == nil {
			out.State = strings.ToLower(strings.TrimSpace(rep.State))
			out.ElapsedMs = rep.ElapsedMs
			out.UpdatedAt = strings.TrimSpace(rep.UpdatedAt)
			if len(rep.Items) > 0 {
				items := make([]proto.QCItem, 0, len(rep.Items))
				for _, it := range rep.Items {
					st := strings.ToLower(strings.TrimSpace(it.Status))
					if st == "ok" {
						st = "pass"
					}
					items = append(items, proto.QCItem{
						Name:   strings.TrimSpace(it.Name),
						Status: st,
						Detail: strings.TrimSpace(it.Detail),
					})
				}
				out.Items = items
			}
		}
	}

	var passStatusOK bool
	var passTS string
	if raw := s.readTrimmed(DefaultQCPassFile); raw != "" {
		var passDoc struct {
			Status string `json:"status"`
			SN     string `json:"sn"`
			TS     string `json:"ts"`
		}
		if err := json.Unmarshal([]byte(raw), &passDoc); err == nil {
			passStatusOK = strings.EqualFold(strings.TrimSpace(passDoc.Status), "PASS")
			passSN := strings.TrimSpace(passDoc.SN)
			curSN := strings.TrimSpace(sn)
			passTS = strings.TrimSpace(passDoc.TS)
			if passStatusOK && curSN != "" && passSN == curSN {
				out.SNMatch = true
			}
		}
	}

	qcFailRaw := s.readTrimmed(DefaultQCFailFile)
	running := s.isQCRunning() || out.State == "running"
	switch {
	case running:
		out.State = "running"
		out.Passed = false
	case out.State == "fail" || out.State == "timeout":
		out.Passed = false
	case qcFailRaw != "":
		out.State = "fail"
		out.Passed = false
	case passStatusOK:
		out.Passed = out.SNMatch
		if out.State == "" {
			out.State = "pass"
		}
		if out.UpdatedAt == "" {
			out.UpdatedAt = passTS
		}
	default:
		out.Passed = false
	}
	return out
}

func ifaceIPv4(name string) string {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return ""
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok {
			if ip4 := ipnet.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
				return ip4.String()
			}
		}
	}
	return ""
}

// collectAgingStatus 按优先级解析老化实时进度与历史结论，兼容 nvr-os 与 ipc-os 两种持久化 JSON 结构。
// 优先级：PCBA 阶段直接 idle → 实时进度（不与 aging-fail 冲突且非陈旧 pass）→ aging-fail 优先 → 持久化 aging.json → stage 兜底。
func (s *Server) collectAgingStatus(stage string) proto.AgingStatus {
	if stage == "" || stage == "pcba" {
		return proto.AgingStatus{Status: "idle"}
	}

	failRaw := s.readTrimmed(DefaultAgingFailFile)

	// 1. 优先读取实时进度 /run/factory-ctl/aging-progress.json（若 aging-fail 存在则仅放行 fail 态，且非 aging-pass 屏蔽陈旧 pass）
	if raw := s.readTrimmed(DefaultAgingProgressFile); raw != "" {
		if prog, ok := proto.ParseAgingProgressJSON(raw); ok && prog.Status != "" {
			allowByFail := failRaw == "" || strings.EqualFold(prog.Status, "fail")
			allowByPass := !strings.EqualFold(prog.Status, "pass") || stage == "aging-pass"
			if allowByFail && allowByPass {
				return prog
			}
		}
	}

	// 2. 存在老化失败现场文件时优先判 fail（防止旧 /userdata/.factory-ctl-aging.json PASS 残余截胡）
	if failRaw != "" {
		ag := proto.ParseAgingFailText(failRaw)
		if raw := s.readTrimmed(DefaultAgingJSONFile); raw != "" {
			if persisted, ok := proto.ParsePersistedAgingJSON(raw); ok && persisted.Status == "fail" {
				if ag.ElapsedS == 0 {
					ag.ElapsedS = persisted.ElapsedS
				}
				if ag.TargetS == 0 {
					ag.TargetS = persisted.TargetS
				}
				if ag.MaxTempC == 0 {
					ag.MaxTempC = persisted.MaxTempC
				}
				if ag.LimitTempC == 0 {
					ag.LimitTempC = persisted.LimitTempC
				}
				if ag.FinishedAt == "" {
					ag.FinishedAt = persisted.FinishedAt
				}
				if len(ag.Loads) == 0 && len(persisted.Loads) > 0 {
					ag.Loads = persisted.Loads
				}
			}
		}
		if len(ag.Loads) == 0 {
			scrRaw := s.readTrimmed(DefaultAgingFailFile + ".screen")
			if scrRaw == "" {
				scrRaw = s.readTrimmed(DefaultAgingScrFile)
			}
			if scrRaw != "" {
				ag.Loads = proto.ParseAgingScreenLoads(scrRaw)
			}
		}
		return ag
	}

	// 3. 回退读取持久化结论 /userdata/.factory-ctl-aging.json（非 aging-pass 阶段忽略陈旧 pass JSON）
	if raw := s.readTrimmed(DefaultAgingJSONFile); raw != "" {
		if ag, ok := proto.ParsePersistedAgingJSON(raw); ok {
			if ag.Status != "pass" || stage == "aging-pass" {
				return ag
			}
		}
	}

	if stage == "aging" || (stage == "pcba-pass" && s.readTrimmed("/run/factory-ctl/mode") == "aging") {
		return proto.AgingStatus{Status: "running"}
	}
	if stage == "aging-pass" {
		return proto.AgingStatus{Status: "pass"}
	}
	return proto.AgingStatus{Status: "idle"}
}

// ParsePersistedAgingJSON 转发至公共 proto.ParsePersistedAgingJSON，保持调用兼容。
func ParsePersistedAgingJSON(raw string) (proto.AgingStatus, bool) {
	return proto.ParsePersistedAgingJSON(raw)
}

func (s *Server) readRecentLog() string {
	raw := s.readTrimmed(DefaultAutoLogFile)
	if raw == "" {
		raw = s.readTrimmed(DefaultAgentLogFile)
	}
	if raw == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	if len(lines) > maxRecentLogLines {
		lines = lines[len(lines)-maxRecentLogLines:]
	}
	joined := strings.Join(lines, "\n")
	if len(joined) > maxRecentLogBytes {
		joined = joined[len(joined)-maxRecentLogBytes:]
	}
	return joined
}
