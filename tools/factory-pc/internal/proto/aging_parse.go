package proto

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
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

// ParseAgingProgressJSON 解析结构化 /run/factory-ctl/aging-progress.json。
func ParseAgingProgressJSON(raw string) (AgingStatus, bool) {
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
	for i := range prog.Loads {
		prog.Loads[i].Name = strings.TrimSpace(prog.Loads[i].Name)
		prog.Loads[i].Status = normalizeAgingState(prog.Loads[i].Status)
		prog.Loads[i].Message = strings.TrimSpace(prog.Loads[i].Message)
	}
	return prog, true
}

// ParsePersistedAgingJSON 解析结构化 /userdata/.factory-ctl-aging.json。
func ParsePersistedAgingJSON(raw string) (AgingStatus, bool) {
	var ag AgingStatus
	if err := json.Unmarshal([]byte(raw), &ag); err != nil {
		return AgingStatus{}, false
	}
	ag.Status = normalizeAgingState(ag.Status)
	if ag.Status == "" || ag.Status == "idle" {
		return AgingStatus{}, false
	}
	ag.FailReason = strings.TrimSpace(ag.FailReason)
	ag.FinishedAt = strings.TrimSpace(ag.FinishedAt)
	for i := range ag.Loads {
		ag.Loads[i].Name = strings.TrimSpace(ag.Loads[i].Name)
		ag.Loads[i].Status = normalizeAgingState(ag.Loads[i].Status)
		ag.Loads[i].Message = strings.TrimSpace(ag.Loads[i].Message)
	}
	return ag, true
}

// ParseAgingFailJSON 解析结构化 /userdata/.factory-ctl-aging-fail.json，彻底消除文本正则猜测。
func ParseAgingFailJSON(raw string) (AgingStatus, AgingFailDoc, bool) {
	var doc AgingFailDoc
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return AgingStatus{}, AgingFailDoc{}, false
	}
	doc.Reason = strings.TrimSpace(doc.Reason)
	doc.FinishedAt = strings.TrimSpace(doc.FinishedAt)
	if doc.Reason == "" && doc.ElapsedS == 0 && doc.TargetS == 0 && len(doc.Loads) == 0 {
		return AgingStatus{}, AgingFailDoc{}, false
	}
	ag := AgingStatus{
		Status:     "fail",
		ElapsedS:   doc.ElapsedS,
		TargetS:    doc.TargetS,
		MaxTempC:   doc.MaxTempC,
		LimitTempC: doc.LimitTempC,
		FailReason: doc.Reason,
		FinishedAt: doc.FinishedAt,
	}
	if len(doc.Loads) > 0 {
		names := make([]string, 0, len(doc.Loads))
		for k := range doc.Loads {
			names = append(names, k)
		}
		sort.Strings(names)
		ag.Loads = make([]AgingLoad, 0, len(names))
		for _, name := range names {
			ld := doc.Loads[name]
			ag.Loads = append(ag.Loads, AgingLoad{
				Name:    strings.TrimSpace(name),
				Rounds:  ld.Rounds,
				Status:  normalizeAgingState(ld.Status),
				Message: strings.TrimSpace(ld.Err),
			})
		}
	}
	return ag, doc, true
}

// FormatAgingFailSummary 将结构化老化失败文档格式化为简明可读摘要（供 UI 展示与日志归档）。
func FormatAgingFailSummary(doc AgingFailDoc) string {
	reason := strings.TrimSpace(doc.Reason)
	if reason == "" {
		reason = "aging failed"
	}
	elMin, elSec := doc.ElapsedS/60, doc.ElapsedS%60
	tgtMin, tgtSec := doc.TargetS/60, doc.TargetS%60
	line := fmt.Sprintf("%s (at %02d:%02d of %02d:%02d, max %dC", reason, elMin, elSec, tgtMin, tgtSec, doc.MaxTempC)
	if doc.FinishedAt != "" {
		line += ", " + doc.FinishedAt
	}
	line += ")"
	return line
}
