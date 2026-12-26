package proto

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

var (
	reAgingFailLine    = regexp.MustCompile(`at\s+(\d+):(\d+)\s+of\s+(\d+):(\d+)(?:,\s*max\s+(\d+)C)?(?:,\s*([^\r\n]+))?`)
	reIPCAgingFailLine = regexp.MustCompile(`^AGING FAIL \(([^)]+)\):\s*(.+)$`)
	reIPCMaxTemp       = regexp.MustCompile(`\bmax_temp=(\d+)C?\b`)
	reIPCDDRRounds     = regexp.MustCompile(`\bddr_rounds=(\d+)\b`)
	reIPCNPURounds     = regexp.MustCompile(`\bnpu_rounds=(\d+)\b`)
	reScreenRounds     = regexp.MustCompile(`(?:\b(\d+)\s+rounds\b|\brounds=(\d+)\b)`)
)

func normalizeAgingState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "run", "running":
		return "running"
	case "ok", "pass", "passed":
		return "pass"
	case "fail", "failed", "error":
		return "fail"
	case "idle":
		return "idle"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// UnmarshalJSON 兼容解析新旧 AgingLoad：支持旧版 ipc-os 的大写 status("OK"/"FAIL") 与 detail("rounds=N")。
func (l *AgingLoad) UnmarshalJSON(data []byte) error {
	var wire struct {
		Name    string `json:"name"`
		Rounds  int    `json:"rounds"`
		Status  string `json:"status"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	msg := strings.TrimSpace(wire.Message)
	if msg == "" && strings.TrimSpace(wire.Detail) != "" {
		msg = strings.TrimSpace(wire.Detail)
	}
	rounds := wire.Rounds
	if rounds == 0 && msg != "" {
		if rm := reScreenRounds.FindStringSubmatch(msg); len(rm) >= 3 {
			num := rm[1]
			if num == "" {
				num = rm[2]
			}
			rounds, _ = strconv.Atoi(num)
		}
	}
	*l = AgingLoad{
		Name:    strings.TrimSpace(wire.Name),
		Rounds:  rounds,
		Status:  normalizeAgingState(wire.Status),
		Message: msg,
	}
	return nil
}

// ParseAgingProgressJSON 解析 /run/factory-ctl/aging-progress.json，兼容旧版 status 大小写、detail 与 ts 字段。
func ParseAgingProgressJSON(raw string) (AgingStatus, bool) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return AgingStatus{}, false
	}
	var prog AgingStatus
	if err := json.Unmarshal([]byte(raw), &prog); err != nil {
		return AgingStatus{}, false
	}
	prog.Status = normalizeAgingState(prog.Status)
	if prog.Status == "" {
		return AgingStatus{}, false
	}
	prog.FailReason = strings.TrimSpace(prog.FailReason)
	prog.FinishedAt = strings.TrimSpace(prog.FinishedAt)
	if prog.FinishedAt == "" {
		if v, ok := m["ts"].(string); ok && strings.TrimSpace(v) != "" {
			prog.FinishedAt = strings.TrimSpace(v)
		} else if v, ok := m["time"].(string); ok && strings.TrimSpace(v) != "" {
			prog.FinishedAt = strings.TrimSpace(v)
		}
	}
	if prog.FailReason == "" {
		if v, ok := m["reason"].(string); ok && strings.TrimSpace(v) != "" {
			prog.FailReason = strings.TrimSpace(v)
		}
	}
	return prog, true
}

// ParsePersistedAgingJSON 兼容解析 nvr-os 与 ipc-os 多种 /userdata/.factory-ctl-aging.json 结构：
//   - 新版统一结构（含 status/elapsed_s/target_s/max_temp_c/limit_temp_c/loads/fail_reason/finished_at）
//   - 旧版 nvr-os: {"aging":"PASS","seconds":7200,"max_temp":68,"time":"..."}
//   - 旧版 ipc-os: {"status":"pass","minutes":120,"max_temp_c":64,"ddr_rounds":8,"npu_rounds":200,"finished_at":"..."}
func ParsePersistedAgingJSON(raw string) (AgingStatus, bool) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return AgingStatus{}, false
	}

	var direct AgingStatus
	_ = json.Unmarshal([]byte(raw), &direct)

	ag := AgingStatus{
		Status:     normalizeAgingState(direct.Status),
		ElapsedS:   direct.ElapsedS,
		TargetS:    direct.TargetS,
		TempC:      direct.TempC,
		MaxTempC:   direct.MaxTempC,
		LimitTempC: direct.LimitTempC,
		Loads:      direct.Loads,
		FailReason: strings.TrimSpace(direct.FailReason),
		FinishedAt: strings.TrimSpace(direct.FinishedAt),
	}

	if ag.Status == "" {
		if v, ok := m["aging"].(string); ok && strings.TrimSpace(v) != "" {
			ag.Status = normalizeAgingState(v)
		}
	}
	if ag.Status == "" {
		ag.Status = "idle"
	}

	if ag.ElapsedS <= 0 {
		if v, ok := m["seconds"].(float64); ok && v > 0 {
			ag.ElapsedS = int(v)
		} else if v, ok := m["minutes"].(float64); ok && v > 0 {
			ag.ElapsedS = int(v) * 60
		}
	}
	if ag.TargetS <= 0 {
		if v, ok := m["target_s"].(float64); ok && v > 0 {
			ag.TargetS = int(v)
		} else if ag.Status == "pass" {
			if v, ok := m["seconds"].(float64); ok && v > 0 {
				ag.TargetS = int(v)
			} else if v, ok := m["minutes"].(float64); ok && v > 0 {
				ag.TargetS = int(v) * 60
			}
		}
	}
	if ag.MaxTempC == 0 {
		if v, ok := m["max_temp"].(float64); ok {
			ag.MaxTempC = int(v)
		}
	}
	if ag.TempC == 0 {
		if v, ok := m["temp"].(float64); ok {
			ag.TempC = int(v)
		}
	}
	if ag.FailReason == "" {
		if v, ok := m["reason"].(string); ok && strings.TrimSpace(v) != "" {
			ag.FailReason = strings.TrimSpace(v)
		}
	}
	if ag.FinishedAt == "" {
		if v, ok := m["time"].(string); ok && strings.TrimSpace(v) != "" {
			ag.FinishedAt = strings.TrimSpace(v)
		} else if v, ok := m["ts"].(string); ok && strings.TrimSpace(v) != "" {
			ag.FinishedAt = strings.TrimSpace(v)
		}
	}
	if len(ag.Loads) == 0 {
		if v, ok := m["ddr_rounds"].(float64); ok {
			ag.Loads = append(ag.Loads, AgingLoad{Name: "ddr", Rounds: int(v), Status: ag.Status})
		}
		if v, ok := m["npu_rounds"].(float64); ok {
			ag.Loads = append(ag.Loads, AgingLoad{Name: "npu", Rounds: int(v), Status: ag.Status})
		}
	}
	return ag, ag.Status != "" && ag.Status != "idle"
}

// ParseAgingFailText 解析 /userdata/.factory-ctl-aging-fail 文本，提取失败原因、已跑/目标时长、峰值温度与时间。
func ParseAgingFailText(failRaw string) AgingStatus {
	firstLine := ""
	for _, ln := range strings.Split(strings.ReplaceAll(failRaw, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			firstLine = t
			break
		}
	}
	ag := AgingStatus{
		Status:     "fail",
		FailReason: firstLine,
	}
	if m := reAgingFailLine.FindStringSubmatch(failRaw); len(m) >= 5 {
		elMin, _ := strconv.Atoi(m[1])
		elSec, _ := strconv.Atoi(m[2])
		tgtMin, _ := strconv.Atoi(m[3])
		tgtSec, _ := strconv.Atoi(m[4])
		ag.ElapsedS = elMin*60 + elSec
		ag.TargetS = tgtMin*60 + tgtSec
		if len(m) >= 6 && m[5] != "" {
			ag.MaxTempC, _ = strconv.Atoi(m[5])
		}
		if len(m) >= 7 && strings.TrimSpace(m[6]) != "" {
			ag.FinishedAt = strings.TrimSpace(m[6])
		}
		return ag
	}
	// 兼容 ipc-os 老化失败文本：AGING FAIL (2026-12-26T18:00:00Z): <reason>, max_temp=85C, ddr_rounds=3, npu_rounds=40
	if m := reIPCAgingFailLine.FindStringSubmatch(firstLine); len(m) == 3 {
		ag.FinishedAt = strings.TrimSpace(m[1])
		rest := strings.TrimSpace(m[2])
		reason := rest
		if idx := strings.Index(rest, ", max_temp="); idx >= 0 {
			reason = strings.TrimSpace(rest[:idx])
		}
		if reason != "" {
			ag.FailReason = reason
		}
		if tm := reIPCMaxTemp.FindStringSubmatch(failRaw); len(tm) == 2 {
			ag.MaxTempC, _ = strconv.Atoi(tm[1])
		}
		reasonLow := strings.ToLower(ag.FailReason)
		if dm := reIPCDDRRounds.FindStringSubmatch(failRaw); len(dm) == 2 {
			r, _ := strconv.Atoi(dm[1])
			st := "pass"
			if strings.Contains(reasonLow, "ddr") || strings.Contains(reasonLow, "memtester") || r == 0 {
				st = "fail"
			}
			ag.Loads = append(ag.Loads, AgingLoad{Name: "ddr", Rounds: r, Status: st})
		}
		if nm := reIPCNPURounds.FindStringSubmatch(failRaw); len(nm) == 2 {
			r, _ := strconv.Atoi(nm[1])
			st := "pass"
			if strings.Contains(reasonLow, "npu") || r == 0 {
				st = "fail"
			}
			ag.Loads = append(ag.Loads, AgingLoad{Name: "npu", Rounds: r, Status: st})
		}
	}
	return ag
}

// ParseAgingScreenLoads 解析老化 screen 快照（每行 name|status|sec|message），保留消息内可能的 '|' 并兼容多种轮次格式。
func ParseAgingScreenLoads(scrRaw string) []AgingLoad {
	var loads []AgingLoad
	for _, line := range strings.Split(strings.ReplaceAll(scrRaw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		parts := strings.SplitN(trimmed, "|", 4)
		if len(parts) < 4 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		if name == "" || strings.EqualFold(name, "thermal") {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(parts[1]))
		switch st {
		case "run", "running":
			st = "running"
		case "ok", "pass":
			st = "pass"
		case "fail":
			st = "fail"
		}
		msg := strings.TrimSpace(parts[3])
		rounds := 0
		if rm := reScreenRounds.FindStringSubmatch(msg); len(rm) >= 3 {
			num := rm[1]
			if num == "" {
				num = rm[2]
			}
			rounds, _ = strconv.Atoi(num)
		}
		loads = append(loads, AgingLoad{
			Name:    name,
			Status:  st,
			Rounds:  rounds,
			Message: msg,
		})
	}
	return loads
}
