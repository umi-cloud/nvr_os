package proto

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

var (
	reAgingFailLine = regexp.MustCompile(`at\s+(\d+):(\d+)\s+of\s+(\d+):(\d+)(?:,\s*max\s+(\d+)C)?(?:,\s*([^\r\n]+))?`)
	reScreenRounds  = regexp.MustCompile(`(?:\b(\d+)\s+rounds\b|\brounds=(\d+)\b)`)
)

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
		Status:     strings.ToLower(strings.TrimSpace(direct.Status)),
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
			ag.Status = strings.ToLower(strings.TrimSpace(v))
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
