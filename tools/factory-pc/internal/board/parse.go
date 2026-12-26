package board

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Profile 描述探测到的板型档案（完全由板端 capabilities 声明驱动，不再按板型名子串猜测）。
type Profile struct {
	Board    string `json:"board"`
	OSFamily string `json:"os_family"`
	MACCount int    `json:"mac_count"`
	SNPrefix string `json:"sn_prefix,omitempty"`
}

// ProfileFromCapabilities 由板端 /etc/nvr/factory-board.yaml 或 StatusResponse.Capabilities 构造板型档案。
func ProfileFromCapabilities(boardName, osFamily string, macCount int, snPrefix string) Profile {
	return Profile{
		Board:    strings.TrimSpace(boardName),
		OSFamily: strings.TrimSpace(osFamily),
		MACCount: macCount,
		SNPrefix: strings.ToUpper(strings.TrimSpace(snPrefix)),
	}
}

// StageInfo 为厂商存储区真实身份字段。
type StageInfo struct {
	Stage string
	SN    string
	MAC1  string
	MAC2  string
}

// ParseStageInfo 解析 `factory-ctl stage` 多行输出（stage / sn / mac1 / mac2）。
func ParseStageInfo(out string) StageInfo {
	var info StageInfo
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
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
	return info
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

// TestSummary 汇总测试结果。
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
				if it.Skip {
					res.SkippedAny = true
				}
				res.Items = append(res.Items, it)
			}
			continue
		}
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
		}
		if v, ok := m["result"].(string); ok && v != "" {
			res.Status = strings.ToUpper(v)
		}
		fullOK, _ := m["full"].(bool)
		if !fullOK {
			fullOK, _ = m["full_pass"].(bool)
		}
		res.FullPass = res.Status == "PASS" && fullOK && !res.SkippedAny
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
	reAlphaNum  = regexp.MustCompile(`[0-9A-Za-z]+`)
	reHexRun    = regexp.MustCompile(`[0-9A-Fa-f:-]+`)
	reSingleMAC = regexp.MustCompile(`^(?:[0-9A-Fa-f]{12}|(?:[0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}|(?:[0-9A-Fa-f]{2}-){5}[0-9A-Fa-f]{2})$`)
	reDoubleMAC = regexp.MustCompile(`^[0-9A-Fa-f]{24}$`)
	reStrictSN  = regexp.MustCompile(`^[0-9A-Z]{16}$`)
	reStrictMAC = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)
	reMulticast = regexp.MustCompile(`^[0-9a-f][13579bdf]:`)
)

func normalizeBarcodeInput(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case r == '\u3000': // 全角空格
			b.WriteByte(' ')
		case r >= 0xFF01 && r <= 0xFF5E: // 全角 ASCII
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

// ParseBarcode 解析一次扫码输入：
// - 自动归一化全角字符与控制符（防 Windows 中文输入法干扰扫码枪）；
// - 恰好 16 位字母数字串识别为 SN（出现多个则整条拒绝）；
// - 其余十六进制段必须为合法单 MAC（12 位或 :/- 分隔）或双连写 MAC（24 位）；
// - 拒绝组播 MAC（首字节最低位为 1）。
func ParseBarcode(raw string) (sn string, macs []string, err error) {
	s := normalizeBarcodeInput(raw)
	if s == "" {
		return "", nil, errors.New("扫码内容为空")
	}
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

// ValidateIdentity 强校验准备写入的 SN 与 MAC 列表是否精确匹配板型 capabilities（精确 mac_count 与 sn_prefix）。
func ValidateIdentity(profile Profile, sn, mac1, mac2 string) error {
	if !reStrictSN.MatchString(sn) {
		return fmt.Errorf("SN 须为 16 位大写字母或数字，当前: %q", sn)
	}
	if pfx := strings.ToUpper(strings.TrimSpace(profile.SNPrefix)); pfx != "" && !strings.HasPrefix(sn, pfx) {
		return fmt.Errorf("SN %q 不符合板型 %q 要求的前缀 %q（疑似混板，已拦截）", sn, profile.Board, pfx)
	}
	if profile.MACCount < 1 {
		return fmt.Errorf("板型 %q 缺少有效 mac_count 声明（当前: %d）", profile.Board, profile.MACCount)
	}
	m1 := strings.ToLower(strings.TrimSpace(mac1))
	if !reStrictMAC.MatchString(m1) || reMulticast.MatchString(m1) {
		return fmt.Errorf("MAC1 格式非法或为组播地址: %q", mac1)
	}
	m2 := strings.ToLower(strings.TrimSpace(mac2))
	if profile.MACCount == 1 {
		if m2 != "" {
			return fmt.Errorf("单网口板型（mac_count=1）禁止写入 MAC2（收到 %q，疑似混用双网口号池）", m2)
		}
		return nil
	}
	if !reStrictMAC.MatchString(m2) || reMulticast.MatchString(m2) {
		return fmt.Errorf("MAC2 格式非法或为组播地址: %q", mac2)
	}
	if m1 == m2 {
		return fmt.Errorf("MAC1 与 MAC2 不能相同: %s", m1)
	}
	return nil
}

func formatMAC(hex12 string) string {
	h := strings.ToLower(hex12)
	return fmt.Sprintf("%s:%s:%s:%s:%s:%s", h[0:2], h[2:4], h[4:6], h[6:8], h[8:10], h[10:12])
}
