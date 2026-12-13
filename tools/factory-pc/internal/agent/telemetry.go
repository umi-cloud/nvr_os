package agent

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"umi-factory-pc/internal/proto"
)

const (
	DefaultAgingProgressFile = "/run/factory-ctl/aging-progress.json"
	DefaultQCFailFile        = "/userdata/.factory-ctl-qc-fail"
	DefaultAutoLogFile       = "/run/factory-ctl/auto.log"
	DefaultAgentLogFile      = "/run/factory-ctl/agent.log"
	maxRecentLogLines        = 30
	maxRecentLogBytes        = 4096
)

// collectDeviceInfo 读取主板基础硬件与系统状态（内核、固件版本、槽位、运行时间、温度、内存、真实网卡 MAC）。
func (s *Server) collectDeviceInfo() proto.DeviceInfo {
	info := proto.DeviceInfo{
		Kernel:     s.readTrimmed("/proc/sys/kernel/osrelease"),
		ChipSerial: s.readTrimmed(DefaultDTSerialFile), // 仅作硬件芯片序号展示，绝不参与出厂 SN/拒启判断
	}
	info.FWVersion = s.parseFWVersion()
	info.Slot = parseSlotFromCmdline(s.readTrimmed("/proc/cmdline"))
	info.UptimeS = parseUptimeSeconds(s.readTrimmed("/proc/uptime"))
	info.MemTotalMB = parseMemTotalMB(s.readTrimmed("/proc/meminfo"))
	info.TempC = s.readMaxTempC()
	info.MACs = s.readRealMACs()
	return info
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

func (s *Server) readRealMACs() []string {
	entries, _ := filepath.Glob("/sys/class/net/*")
	sort.Strings(entries)
	var out []string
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
			out = append(out, fmt.Sprintf("%s=%s", name, mac))
		}
	}
	return out
}

// collectAgingStatus 按优先级解析老化实时进度与历史结论，兼容 nvr-os 与 ipc-os 两种持久化 JSON 结构。
func (s *Server) collectAgingStatus(stage string) proto.AgingStatus {
	// 1. 优先读取实时进度 /run/factory-ctl/aging-progress.json
	if raw := s.readTrimmed(DefaultAgingProgressFile); raw != "" {
		var prog proto.AgingStatus
		if err := json.Unmarshal([]byte(raw), &prog); err == nil && prog.Status != "" {
			return prog
		}
	}

	// 2. 回退读取持久化结论 /userdata/.factory-ctl-aging.json（兼容 nvr-os 与 ipc-os）
	if raw := s.readTrimmed(DefaultAgingJSONFile); raw != "" {
		if ag, ok := ParsePersistedAgingJSON(raw); ok {
			return ag
		}
	}

	// 3. 回退读取老化失败现场 /userdata/.factory-ctl-aging-fail
	if failRaw := s.readTrimmed(DefaultAgingFailFile); failRaw != "" {
		firstLine := strings.SplitN(failRaw, "\n", 2)[0]
		return proto.AgingStatus{
			Status:     "fail",
			FailReason: strings.TrimSpace(firstLine),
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

// ParsePersistedAgingJSON 兼容解析 nvr-os 与 ipc-os 两种 /userdata/.factory-ctl-aging.json。
// - nvr-os: {"aging":"PASS","seconds":7200,"max_temp":68,"time":"..."}
// - ipc-os: {"status":"pass","minutes":120,"max_temp_c":64,"ddr_rounds":8,"npu_rounds":200,"finished_at":"..."}
func ParsePersistedAgingJSON(raw string) (proto.AgingStatus, bool) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return proto.AgingStatus{}, false
	}
	ag := proto.AgingStatus{Status: "idle"}

	if v, ok := m["status"].(string); ok && v != "" {
		ag.Status = strings.ToLower(strings.TrimSpace(v))
	} else if v, ok := m["aging"].(string); ok && v != "" {
		ag.Status = strings.ToLower(strings.TrimSpace(v))
	}
	if v, ok := m["seconds"].(float64); ok && v > 0 {
		ag.ElapsedS = int(v)
		ag.TargetS = int(v)
	}
	if v, ok := m["minutes"].(float64); ok && v > 0 {
		ag.ElapsedS = int(v) * 60
		ag.TargetS = int(v) * 60
	}
	if v, ok := m["max_temp_c"].(float64); ok {
		ag.MaxTempC = int(v)
	} else if v, ok := m["max_temp"].(float64); ok {
		ag.MaxTempC = int(v)
	}
	if v, ok := m["reason"].(string); ok && v != "" {
		ag.FailReason = v
	} else if v, ok := m["fail_reason"].(string); ok && v != "" {
		ag.FailReason = v
	}
	if v, ok := m["finished_at"].(string); ok && v != "" {
		ag.FinishedAt = v
	} else if v, ok := m["time"].(string); ok && v != "" {
		ag.FinishedAt = v
	}
	if v, ok := m["ddr_rounds"].(float64); ok {
		ag.Loads = append(ag.Loads, proto.AgingLoad{Name: "ddr", Rounds: int(v), Status: ag.Status})
	}
	if v, ok := m["npu_rounds"].(float64); ok {
		ag.Loads = append(ag.Loads, proto.AgingLoad{Name: "npu", Rounds: int(v), Status: ag.Status})
	}
	return ag, ag.Status != "idle"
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
