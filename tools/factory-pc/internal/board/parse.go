package board

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Profile 描述探测到的板型与 OS 家族（nvr-os 双网口 / ipc-os 单网口）。
type Profile struct {
	Board    string `json:"board"`
	OSFamily string `json:"os_family"` // "nvr-os" 或 "ipc-os"
	MACCount int    `json:"mac_count"` // 2 (NVR) 或 1 (IPC)
}

// DetectProfile 根据 /etc/nvr/board 内容构建板型档案。
func DetectProfile(boardRaw string) Profile {
	b := strings.TrimSpace(boardRaw)
	if strings.Contains(strings.ToLower(b), "-ipc") || strings.HasPrefix(strings.ToLower(b), "ipc-") {
		return Profile{Board: b, OSFamily: "ipc-os", MACCount: 1}
	}
	return Profile{Board: b, OSFamily: "nvr-os", MACCount: 2}
}

// StageInfo 为 factory-ctl stage 返回的出厂存储区真实身份字段。
type StageInfo struct {
	Stage string
	SN    string
	MAC1  string
	MAC2  string
}

// ParseStageInfo 兼容旧单行与新多行 `factory-ctl stage` 输出（stage / sn / mac1 / mac2）。
func ParseStageInfo(out string) StageInfo {
	var info StageInfo
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	var firstNonEmpty string
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if firstNonEmpty == "" {
			firstNonEmpty = line
		}
		if idx := strings.Index(line, ":"); idx > 0 {
			key := strings.ToLower(strings.TrimSpace(line[:idx]))
			val := strings.TrimSpace(line[idx+1:])
			switch key {
			case "stage":
				info.Stage = normalizeStage(val)
			case "sn":
				info.SN = normalizeEmpty(val)
			case "mac1", "mac":
				info.MAC1 = strings.ToLower(normalizeEmpty(val))
			case "mac2":
				info.MAC2 = strings.ToLower(normalizeEmpty(val))
			}
		}
	}
	if info.Stage == "" && firstNonEmpty != "" && !strings.Contains(firstNonEmpty, ":") {
		info.Stage = normalizeStage(firstNonEmpty)
	}
	return info
}

// ParseStage 兼容旧调用方，返回 stage 与 sn。
func ParseStage(out string) (stage string, sn string) {
	info := ParseStageInfo(out)
	return info.Stage, info.SN
}

func normalizeEmpty(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || s == "<empty>" || s == "(empty)" || s == "-" || s == "none" {
		return ""
	}
	return s
}

func normalizeStage(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || s == "<empty>" || s == "(empty)" || s == "none" {
		return ""
	}
	return s
}

// ItemResult 单项测试结果。
type ItemResult struct {
	Item string `json:"item"`
	Pass bool   `json:"pass"`
	Skip bool   `json:"skip,omitempty"`
	Msg  string `json:"msg"`
	Sec  int    `json:"sec"`
}

// TestSummary 汇总测试结果，统一兼容 nvr-os 与 ipc-os JSON 字段口径。
type TestSummary struct {
	Board      string       `json:"board"`
	Stage      string       `json:"stage"`
	SN         string       `json:"sn"`
	Status     string       `json:"status"` // RUNNING / PASS / FAIL / PROVISIONED / ""
	FullPass   bool         `json:"full_pass"`
	Failed     []string     `json:"failed,omitempty"`
	Time       string       `json:"time,omitempty"`
	Items      []ItemResult `json:"items"`
	SkippedAny bool         `json:"skipped_any"`
}

// ParseResult 解析 `factory-ctl result` 输出（前若干行为单项 JSON，末行为汇总 JSON）。
func ParseResult(out string) TestSummary {
	res := TestSummary{Items: []ItemResult{}}
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue
		}
		if _, hasItem := m["item"]; hasItem {
			var it ItemResult
			if err := json.Unmarshal([]byte(line), &it); err == nil {
				// 兼容 ipc-os 单项字段：status ("PASS"/"FAIL"/"SKIP") / seconds / message
				if st, ok := m["status"].(string); ok {
					switch strings.ToUpper(strings.TrimSpace(st)) {
					case "PASS", "OK":
						it.Pass = true
					case "SKIP", "SKIPPED":
						it.Skip = true
					case "FAIL", "ERROR":
						it.Pass = false
					}
				}
				if _, hasMsg := m["msg"]; !hasMsg {
					if msg, ok := m["message"].(string); ok {
						it.Msg = msg
					}
				}
				if _, hasSec := m["sec"]; !hasSec {
					if sec, ok := m["seconds"].(float64); ok {
						it.Sec = int(sec)
					}
				}
				if it.Skip {
					res.SkippedAny = true
				}
				res.Items = append(res.Items, it)
			}
			continue
		}
		// 汇总行：同时兼容 nvr-os (result/full/time) 与 ipc-os (overall/full_pass/ts)
		if v, ok := m["board"].(string); ok {
			res.Board = v
		}
		if v, ok := m["stage"].(string); ok {
			res.Stage = normalizeStage(v)
		}
		if v, ok := m["sn"].(string); ok {
			res.SN = strings.TrimSpace(v)
		}
		if v, ok := m["time"].(string); ok && v != "" {
			res.Time = v
		} else if v, ok := m["ts"].(string); ok && v != "" {
			res.Time = v
		}
		if v, ok := m["result"].(string); ok && v != "" {
			res.Status = strings.ToUpper(v)
		} else if v, ok := m["overall"].(string); ok && v != "" {
			res.Status = strings.ToUpper(v)
		}
		fullNVROK, _ := m["full"].(bool)
		fullIPCOK, _ := m["full_pass"].(bool)
		res.FullPass = res.Status == "PASS" && (fullNVROK || fullIPCOK) && !res.SkippedAny
		if arr, ok := m["failed"].([]any); ok {
			res.Failed = res.Failed[:0]
			for _, f := range arr {
				if s, ok := f.(string); ok {
					res.Failed = append(res.Failed, s)
				}
			}
		}
	}
	return res
}

var (
	reAlphaNum   = regexp.MustCompile(`[0-9A-Za-z]+`)
	reHexRun     = regexp.MustCompile(`[0-9A-Fa-f:-]+`)
	reSingleMAC  = regexp.MustCompile(`^(?:[0-9A-Fa-f]{12}|(?:[0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}|(?:[0-9A-Fa-f]{2}-){5}[0-9A-Fa-f]{2})$`)
	reDoubleMAC  = regexp.MustCompile(`^[0-9A-Fa-f]{24}$`)
	reStrictSN   = regexp.MustCompile(`^[0-9A-Z]{16}$`)
	reStrictMAC  = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)
	reMulticast  = regexp.MustCompile(`^[0-9a-f][13579bdf]:`)
)

func normalizeBarcodeInput(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case r == '\u3000': // 全角空格
			b.WriteByte(' ')
		case r >= 0xFF01 && r <= 0xFF5E: // 全角 ASCII（如 ：－０-９Ａ-Ｚａ-ｚ）
			b.WriteRune(r - 0xFEE0)
		case r == '—' || r == '–' || r == '－':
			b.WriteByte('-')
		case r == '\r' || r == '\n' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7F: // 剥离不可见控制符
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// ParseBarcode 解析一次扫码输入，与 factory-ctl scan_fields 规则保持一致：
// - 自动归一化全角字符与控制符（防 Windows 中文输入法干扰扫码枪）；
// - 恰好 16 位字母数字串识别为 SN（出现多个则整条拒绝）；
// - 其余十六进制段必须为合法单 MAC（12 位或 :/- 分隔）或双连写 MAC（24 位）；
// - 拒绝组播 MAC（首字节最低位为 1）。
func ParseBarcode(raw string) (sn string, macs []string, err error) {
	s := normalizeBarcodeInput(raw)
	if s == "" {
		return "", nil, errors.New("扫码内容为空")
	}
	// 提取 16 位 SN（统一转为全大写，防 Windows Caps Lock 翻转大小写）
	rawSN := ""
	for _, tok := range reAlphaNum.FindAllString(s, -1) {
		if len(tok) == 16 {
			if sn != "" {
				return "", nil, errors.New("单次扫码包含多个 16 位 SN，请重新扫码")
			}
			rawSN = tok
			sn = strings.ToUpper(tok)
		}
	}
	rest := s
	if rawSN != "" {
		rest = strings.Replace(rest, rawSN, " ", 1)
	}
	for _, run := range reHexRun.FindAllString(rest, -1) {
		hex := strings.ReplaceAll(strings.ReplaceAll(run, ":", ""), "-", "")
		if hex == "" {
			continue
		}
		switch {
		case reSingleMAC.MatchString(run):
			m := formatMAC(hex)
			if reMulticast.MatchString(m) {
				return "", nil, fmt.Errorf("非法组播 MAC: %s", m)
			}
			macs = append(macs, m)
		case reDoubleMAC.MatchString(run):
			for _, part := range []string{hex[:12], hex[12:]} {
				m := formatMAC(part)
				if reMulticast.MatchString(m) {
					return "", nil, fmt.Errorf("非法组播 MAC: %s", m)
				}
				macs = append(macs, m)
			}
		default:
			return "", nil, fmt.Errorf("无法识别的条码片段 %q，请重新扫码", run)
		}
	}
	if sn == "" && len(macs) == 0 {
		return "", nil, errors.New("未识别到有效 SN 或 MAC，请重新扫码")
	}
	return sn, macs, nil
}

// ValidateIdentity 校验准备写入的 SN 与 MAC 列表是否符合板型要求。
func ValidateIdentity(profile Profile, sn, mac1, mac2 string) error {
	if !reStrictSN.MatchString(sn) {
		return fmt.Errorf("SN 须为 16 位大写字母或数字，当前: %q", sn)
	}
	m1 := strings.ToLower(strings.TrimSpace(mac1))
	if !reStrictMAC.MatchString(m1) || reMulticast.MatchString(m1) {
		return fmt.Errorf("MAC1 格式非法或为组播地址: %q", mac1)
	}
	if profile.MACCount >= 2 {
		m2 := strings.ToLower(strings.TrimSpace(mac2))
		if !reStrictMAC.MatchString(m2) || reMulticast.MatchString(m2) {
			return fmt.Errorf("MAC2 格式非法或为组播地址: %q", mac2)
		}
		if m1 == m2 {
			return fmt.Errorf("MAC1 与 MAC2 不能相同: %s", m1)
		}
	}
	return nil
}

func formatMAC(hex12 string) string {
	h := strings.ToLower(hex12)
	return fmt.Sprintf("%s:%s:%s:%s:%s:%s", h[0:2], h[2:4], h[4:6], h[6:8], h[8:10], h[10:12])
}
