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

	"factory-pc/internal/factoryctl"
	"factory-pc/internal/factoryctl/items"
	"factory-pc/internal/proto"
)

const (
	DefaultAgingProgressFile = "/run/factory-ctl/aging-progress.json"
	DefaultQCReportFile      = "/run/factory-ctl/qc.json"
	DefaultQCPassFile        = "/run/factory-ctl/qc-pass.json"
	DefaultQCFailFile        = "/userdata/.factory-ctl-qc-fail.json"
	DefaultAutoLogFile       = "/run/factory-ctl/auto.log"
	DefaultAgentLogFile      = "/run/factory-ctl/agent.log"
	maxRecentLogLines        = 30
	maxRecentLogBytes        = 4096
)

var reEthtoolSpeed = regexp.MustCompile(`(?i)Speed:\s*(\d+)\s*(Mb/s|Gb/s)`)

// collectDeviceInfo 读取主板基础硬件与系统状态（内核、固件版本、槽位、运行时间、温度、内存、真实网卡 MAC）。
func (s *Server) collectDeviceInfo(ctx context.Context) proto.DeviceInfo {
	info := proto.DeviceInfo{
		Kernel:     s.readTrimmed("/proc/sys/kernel/osrelease"),
		ChipSerial: s.readTrimmed(DefaultDTSerialFile),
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
	_ = os.WriteFile(s.pcAttachedFile, []byte(s.nowFn().UTC().Format(time.RFC3339)+"\n"), 0o644)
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

// readNICSpeed 按网卡 carrier 边沿缓存 30s，消除 30 台老化架每 2s 高频 fork ethtool/dmesg 抖动。
func (s *Server) readNICSpeed(ctx context.Context, name, speedPath string, carrier bool, dmesgCache *string, dmesgLoaded *bool) int {
	now := s.nowFn()
	s.nicSpeedMu.Lock()
	if cached, ok := s.nicSpeedCache[name]; ok && cached.carrier == carrier && now.Sub(cached.cachedAt) < nicSpeedCacheTTL {
		s.nicSpeedMu.Unlock()
		return cached.speedMbps
	}
	s.nicSpeedMu.Unlock()

	speed := s.probeNICSpeedUncached(ctx, name, speedPath, carrier, dmesgCache, dmesgLoaded)

	s.nicSpeedMu.Lock()
	s.nicSpeedCache[name] = nicSpeedCacheEntry{
		carrier:   carrier,
		speedMbps: speed,
		cachedAt:  now,
	}
	s.nicSpeedMu.Unlock()
	return speed
}

func (s *Server) probeNICSpeedUncached(ctx context.Context, name, speedPath string, carrier bool, dmesgCache *string, dmesgLoaded *bool) int {
	raw, err := s.readFile(speedPath)
	if err == nil {
		if sp, perr := strconv.Atoi(strings.TrimSpace(strings.ReplaceAll(string(raw), "\x00", ""))); perr == nil && sp > 0 {
			return sp
		}
	}
	if !carrier {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.exec != nil {
		ethCtx, cancelEth := context.WithTimeout(ctx, 2*time.Second)
		ethOut, _, ethErr := s.exec.Run(ethCtx, "ethtool", name)
		cancelEth()
		if ethErr == nil {
			if sp := parseEthtoolSpeedMbps(ethOut); sp > 0 {
				return sp
			}
		}
	}
	// IEEE 802.3 phydev/phy_registers 解码（无需 fork，解决 rk_gmac-dwmac 在 dmesg 轮转后报 0M 的真机缺陷）
	phyRegPath := filepath.Join(filepath.Dir(speedPath), "phydev", "phy_registers")
	if phyRaw, perr := s.readFile(phyRegPath); perr == nil {
		if sp, _, ok := items.DecodePHYRegisters(string(phyRaw)); ok && sp > 0 {
			return sp
		}
	}
	if s.exec == nil {
		return 0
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

func (s *Server) readQCFailSummary() string {
	raw := s.readTrimmed(s.qcFailFile)
	if raw == "" {
		return ""
	}
	var doc proto.QCFailDoc
	if err := json.Unmarshal([]byte(raw), &doc); err == nil && (doc.Reason != "" || len(doc.FailedItems) > 0) {
		if doc.Reason != "" {
			return doc.Reason
		}
		return strings.Join(doc.FailedItems, ", ")
	}
	return raw
}

// collectQCStatus 读取统一整机快检报告 /run/factory-ctl/qc.json 与 tmpfs 通过凭证 /run/factory-ctl/qc-pass.json，
// 强校验 status == "PASS"、sn == curSN 且 boot_id == curBootID。
func (s *Server) collectQCStatus(sn, curBootID string) proto.QCStatus {
	var out proto.QCStatus

	if raw := s.readTrimmed(s.qcReportFile); raw != "" {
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
	if raw := s.readTrimmed(s.qcPassFile); raw != "" {
		var passDoc proto.QCPassDoc
		if err := json.Unmarshal([]byte(raw), &passDoc); err == nil {
			passStatusOK = strings.EqualFold(strings.TrimSpace(passDoc.Status), "PASS")
			passSN := strings.TrimSpace(passDoc.SN)
			passBoot := strings.TrimSpace(passDoc.BootID)
			curSN := strings.TrimSpace(sn)
			passTS = strings.TrimSpace(passDoc.TS)
			out.BootID = passBoot
			if passStatusOK && curSN != "" && passSN == curSN {
				out.SNMatch = true
			}
			if curBootID == "" {
				out.BootMatch = passStatusOK
			} else if passStatusOK && passBoot != "" && passBoot == curBootID {
				out.BootMatch = true
			}
		}
	}

	qcFailRaw := s.readQCFailSummary()
	// 若 qc.json 停留在 running 但本进程未跑 QC 且 qc.lock 未被任何活进程持有，说明外部快检进程已异常退出，自动收敛为 fail
	if !s.isQCRunning() && out.State == "running" && s.qcLockFile != "" {
		s.reconcileStaleQCRunning(&out, sn)
	}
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
		out.Passed = out.SNMatch && out.BootMatch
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

// reconcileStaleQCRunning 通过非阻塞 flock 探活检测快检进程是否已异常退出：
// 若能立即拿到 qc.lock 且 qc.json 仍停在 running，则原子收敛为 fail 并写明原因，让 PC 端重测按钮恢复可点。
func (s *Server) reconcileStaleQCRunning(out *proto.QCStatus, sn string) {
	lock, err := factoryctl.AcquireLock(s.qcLockFile)
	if err != nil {
		return // qc.lock 仍被活进程持有，维持 running
	}
	defer lock.Release()

	// 持锁后复查一次 qc.json，避免外部快检在拿锁瞬间刚正常收尾写盘
	type qcReportDoc struct {
		SchemaVersion int            `json:"schema_version"`
		Board         string         `json:"board"`
		SN            string         `json:"sn"`
		State         string         `json:"state"`
		ElapsedMs     int64          `json:"elapsed_ms"`
		UpdatedAt     string         `json:"updated_at"`
		Items         []proto.QCItem `json:"items"`
	}
	var doc qcReportDoc
	if raw := s.readTrimmed(s.qcReportFile); raw != "" {
		if jerr := json.Unmarshal([]byte(raw), &doc); jerr == nil {
			st := strings.ToLower(strings.TrimSpace(doc.State))
			if st != "" && st != "running" {
				out.State = st
				return
			}
		}
	}

	const reason = "快检进程异常退出（未持有 qc.lock），状态已自动收敛为失败，请点击重测快检"
	prof, _ := s.boardProfileAndCaps()
	if doc.SchemaVersion == 0 {
		doc.SchemaVersion = 1
	}
	if doc.Board == "" {
		doc.Board = prof.Board
	}
	if doc.SN == "" {
		doc.SN = sn
	}
	doc.State = "fail"
	doc.UpdatedAt = s.nowFn().UTC().Format(time.RFC3339)
	doc.Items = append(doc.Items, proto.QCItem{Name: "qc", Status: "fail", Detail: reason})
	if payload, merr := json.Marshal(doc); merr == nil && s.qcReportFile != "" {
		_ = factoryctl.AtomicWriteFile(s.qcReportFile, append(payload, '\n'), 0o644)
	}
	out.State = "fail"
	out.Passed = false
	out.UpdatedAt = doc.UpdatedAt
	out.Items = doc.Items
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

// collectAgingStatus 从结构化 JSON（aging-progress.json / .factory-ctl-aging-fail.json / .factory-ctl-aging.json）读取老化状态。
func (s *Server) collectAgingStatus(stage string) (proto.AgingStatus, string) {
	if stage == "" || stage == "pcba" {
		return proto.AgingStatus{Status: "idle"}, ""
	}

	var failSummary string
	var failStatus proto.AgingStatus
	hasFail := false
	if failRaw := s.readTrimmed(s.agingFailFile); failRaw != "" {
		if ag, doc, ok := proto.ParseAgingFailJSON(failRaw); ok {
			hasFail = true
			failStatus = ag
			failSummary = proto.FormatAgingFailSummary(doc)
		}
	}

	// 1. 实时进度（若存在持久化 aging-fail.json，仅放行 fail 态，且非 aging-pass 屏蔽陈旧 pass）
	if raw := s.readTrimmed(s.agingProgFile); raw != "" {
		if prog, ok := proto.ParseAgingProgressJSON(raw); ok && prog.Status != "" {
			allowByFail := !hasFail || strings.EqualFold(prog.Status, "fail")
			allowByPass := !strings.EqualFold(prog.Status, "pass") || stage == "aging-pass"
			if allowByFail && allowByPass {
				return prog, failSummary
			}
		}
	}

	// 2. 结构化持久化老化失败文档优先
	if hasFail {
		return failStatus, failSummary
	}

	// 3. 结构化持久化老化结论（非 aging-pass 阶段忽略陈旧 pass）
	if raw := s.readTrimmed(s.agingJSONFile); raw != "" {
		if ag, ok := proto.ParsePersistedAgingJSON(raw); ok {
			if ag.Status != "pass" || stage == "aging-pass" {
				return ag, ""
			}
		}
	}

	if stage == "aging" || (stage == "pcba-pass" && s.readTrimmed("/run/factory-ctl/mode") == "aging") {
		return proto.AgingStatus{Status: "running"}, ""
	}
	if stage == "aging-pass" {
		return proto.AgingStatus{Status: "pass"}, ""
	}
	return proto.AgingStatus{Status: "idle"}, ""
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
