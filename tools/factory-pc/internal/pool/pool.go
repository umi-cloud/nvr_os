package pool

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"factory-pc/internal/board"
)

const (
	StatusPending  = "pending"
	StatusReserved = "reserved"
	StatusUsed     = "used"
	StatusSkipped  = "skipped"

	stateFileName = "identity-pool.json"
)

// ErrConflict 表示号池条目状态冲突（混板、网口数不匹配、已被使用、被其他板保留或与提交值不符）。
var ErrConflict = errors.New("号池条目状态冲突")

// Entry 为一条编排好的主板身份（SN + 1~2 个 MAC + 可选目标板型）及其生命周期状态。
type Entry struct {
	Index              int    `json:"index"`
	SN                 string `json:"sn"`
	MAC1               string `json:"mac1"`
	MAC2               string `json:"mac2,omitempty"`
	TargetBoard        string `json:"target_board,omitempty"` // 来自 CSV 可选第 4 列 board，防混板
	Status             string `json:"status"`                 // pending | reserved | used | skipped
	ReservedAtUTC      string `json:"reserved_at_utc,omitempty"`
	ReservedChipSerial string `json:"reserved_chip_serial,omitempty"`
	ReservedIP         string `json:"reserved_ip,omitempty"`
	ReservedBootNonce  string `json:"reserved_boot_nonce,omitempty"`
	UsedAtUTC          string `json:"used_at_utc,omitempty"`
	CertSN             string `json:"cert_sn,omitempty"`
	Board              string `json:"board,omitempty"`
	Operator           string `json:"operator,omitempty"`
	Note               string `json:"note,omitempty"`
}

// Snapshot 为持久化到 <log_dir>/identity-pool.json 的完整号池状态。
type Snapshot struct {
	SourceName string  `json:"source_name"`
	ImportedAt string  `json:"imported_at_utc"`
	UpdatedAt  string  `json:"updated_at_utc"`
	Entries    []Entry `json:"entries"`
}

// Summary 为前端状态栏与预览区使用的轻量化号池摘要。
type Summary struct {
	Loaded     bool    `json:"loaded"`
	SourceName string  `json:"source_name,omitempty"`
	ImportedAt string  `json:"imported_at_utc,omitempty"`
	Total      int     `json:"total"`
	Pending    int     `json:"pending"`
	Reserved   int     `json:"reserved"`
	Used       int     `json:"used"`
	Skipped    int     `json:"skipped"`
	NextEntry  *Entry  `json:"next_entry,omitempty"`
	NextNotice string  `json:"next_notice,omitempty"`
	Preview    []Entry `json:"preview,omitempty"`
}

// MatchQuery 描述当前待匹配主板的精确约束（板型、网口数、SN 前缀、身份与连接上下文）。
type MatchQuery struct {
	BoardSN    string
	ChipSerial string
	BoardName  string
	SNPrefix   string
	MACCount   int
	IP         string
	BootNonce  string
}

// ReserveRequest 描述向主板写号前原子锁定条目的完整校验参数。
type ReserveRequest struct {
	SN             string
	MAC1           string
	MAC2           string
	MACCount       int
	BoardName      string
	SNPrefix       string
	ChipSerial     string
	IP             string
	BootNonce      string
	AllowReuseUsed bool // 仅当返修板（stage=pcba 且板端已有同一 SN）续办时置 true
}

// ImportResult 描述一次 CSV 导入的统计结果。
type ImportResult struct {
	SourceName  string `json:"source_name"`
	Total       int    `json:"total"`
	Pending     int    `json:"pending"`
	AlreadyUsed int    `json:"already_used"`
}

// Store 管理本地持久化 SN/MAC 号池，保证原子落盘与跨重启断点防重号。
type Store struct {
	Dir string
	Now func() time.Time

	mu   sync.Mutex
	snap Snapshot
}

// Open 从 <dir>/identity-pool.json 恢复已有号池状态；文件不存在时返回空号池。
func Open(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	s := &Store{Dir: dir, Now: time.Now}
	raw, err := os.ReadFile(s.statePath())
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("读取号池状态文件失败: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(raw, &s.snap); err != nil {
		return nil, fmt.Errorf("解析号池状态文件失败（%s）: %w", s.statePath(), err)
	}
	return s, nil
}

func (s *Store) statePath() string {
	return filepath.Join(s.Dir, stateFileName)
}

func (s *Store) nowUTC() string {
	fn := s.Now
	if fn == nil {
		fn = time.Now
	}
	return fn().UTC().Format(time.RFC3339)
}

// Loaded 返回当前是否已加载非空号池。
func (s *Store) Loaded() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.snap.Entries) > 0
}

// ParseCSV 解析编排好的号池 CSV（支持 sn,mac1[,mac2[,board]]，可选表头与 UTF-8 BOM）。
// 严格校验 16 位 SN、合法单播 MAC，并拒绝 CSV 内部任何重复 SN 或重复 MAC。
func ParseCSV(raw string) ([]Entry, error) {
	clean := strings.TrimPrefix(raw, "\uFEFF")
	r := csv.NewReader(strings.NewReader(clean))
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true

	var entries []Entry
	seenSN := make(map[string]int)
	seenMAC := make(map[string]string)

	lineNo := 0
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		lineNo++
		if err != nil {
			return nil, fmt.Errorf("第 %d 行 CSV 格式错误: %w", lineNo, err)
		}
		for i := range rec {
			rec[i] = strings.TrimSpace(rec[i])
		}
		if isBlankRow(rec) || strings.HasPrefix(rec[0], "#") {
			continue
		}
		if len(entries) == 0 && isHeaderRow(rec) {
			continue
		}
		if len(rec) < 2 {
			return nil, fmt.Errorf("第 %d 行至少需要 sn,mac1 两列", lineNo)
		}
		sn := normalizeSN(rec[0])
		mac1, err := normalizeStrictMAC(rec[1])
		if err != nil {
			return nil, fmt.Errorf("第 %d 行 MAC1 无效: %w", lineNo, err)
		}
		mac2 := ""
		if len(rec) >= 3 && rec[2] != "" {
			mac2, err = normalizeStrictMAC(rec[2])
			if err != nil {
				return nil, fmt.Errorf("第 %d 行 MAC2 无效: %w", lineNo, err)
			}
		}
		targetBoard := ""
		if len(rec) >= 4 && rec[3] != "" {
			targetBoard = strings.TrimSpace(rec[3])
		}
		prof := board.Profile{MACCount: 1}
		if mac2 != "" {
			prof.MACCount = 2
		}
		if err := board.ValidateIdentity(prof, sn, mac1, mac2); err != nil {
			return nil, fmt.Errorf("第 %d 行（SN=%s）校验失败: %w", lineNo, sn, err)
		}
		if prev, dup := seenSN[sn]; dup {
			return nil, fmt.Errorf("第 %d 行 SN 重复：%s（与第 %d 行冲突）", lineNo, sn, prev)
		}
		if prevSN, dup := seenMAC[mac1]; dup {
			return nil, fmt.Errorf("第 %d 行 MAC1 重复：%s（已被 %s 占用）", lineNo, mac1, prevSN)
		}
		if mac2 != "" {
			if prevSN, dup := seenMAC[mac2]; dup {
				return nil, fmt.Errorf("第 %d 行 MAC2 重复：%s（已被 %s 占用）", lineNo, mac2, prevSN)
			}
		}
		seenSN[sn] = lineNo
		seenMAC[mac1] = sn
		if mac2 != "" {
			seenMAC[mac2] = sn
		}
		entries = append(entries, Entry{
			Index:       len(entries) + 1,
			SN:          sn,
			MAC1:        mac1,
			MAC2:        mac2,
			TargetBoard: targetBoard,
			Status:      StatusPending,
		})
	}
	if len(entries) == 0 {
		return nil, errors.New("CSV 中未解析到任何有效 SN/MAC 条目")
	}
	return entries, nil
}

func isBlankRow(rec []string) bool {
	for _, col := range rec {
		if col != "" {
			return false
		}
	}
	return true
}

func isHeaderRow(rec []string) bool {
	c0 := strings.ToLower(rec[0])
	c1 := ""
	if len(rec) > 1 {
		c1 = strings.ToLower(rec[1])
	}
	return (c0 == "sn" || c0 == "device_sn") && (c1 == "mac1" || c1 == "mac" || c1 == "eth0_mac")
}

func normalizeStrictMAC(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("MAC 为空")
	}
	hex := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(s, ":", ""), "-", ""))
	if len(hex) != 12 {
		return "", fmt.Errorf("格式应为 12 位十六进制或冒号分隔，当前: %q", raw)
	}
	for _, ch := range hex {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return "", fmt.Errorf("包含非法十六进制字符: %q", raw)
		}
	}
	return fmt.Sprintf("%s:%s:%s:%s:%s:%s", hex[0:2], hex[2:4], hex[4:6], hex[6:8], hex[8:10], hex[10:12]), nil
}

type ledgerOccupied struct {
	usedSNs  map[string]string // sn -> certSN (或备注)
	usedMACs map[string]string // mac -> sn
}

type ledgerScanCacheEntry struct {
	fingerprint string
	data        ledgerOccupied
}

var (
	ledgerScanMu    sync.Mutex
	ledgerScanCache = make(map[string]ledgerScanCacheEntry)
)

// scanUsedLedger 扫描 <dir>/factory-log-*.csv 中已占用的 SN 与 MAC：
// 包含 PASS(pcba-pass/shipped/cert_sn!="") 以及 stage_after == "pcba"（写号落板但发证断网）的全部记录，
// 防止重导 CSV 或扫码把已写板身份再次发给第二块空板。
func scanUsedLedger(dir string) ledgerOccupied {
	empty := func() ledgerOccupied {
		return ledgerOccupied{
			usedSNs:  make(map[string]string),
			usedMACs: make(map[string]string),
		}
	}
	cleanDir := filepath.Clean(dir)
	entries, err := os.ReadDir(cleanDir)
	if err != nil {
		return empty()
	}
	var files []string
	var fpBuilder strings.Builder
	cacheable := true
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "factory-log-") || !strings.HasSuffix(name, ".csv") {
			continue
		}
		fullPath := filepath.Join(cleanDir, name)
		files = append(files, fullPath)
		info, ierr := entry.Info()
		if ierr != nil {
			cacheable = false
			continue
		}
		fmt.Fprintf(&fpBuilder, "%s:%d:%d;", name, info.Size(), info.ModTime().UnixNano())
	}
	if len(files) == 0 {
		ledgerScanMu.Lock()
		delete(ledgerScanCache, cleanDir)
		ledgerScanMu.Unlock()
		return empty()
	}
	fp := fpBuilder.String()

	if cacheable {
		ledgerScanMu.Lock()
		if cached, ok := ledgerScanCache[cleanDir]; ok && cached.fingerprint == fp {
			out := cloneLedgerOccupied(cached.data)
			ledgerScanMu.Unlock()
			return out
		}
		ledgerScanMu.Unlock()
	}

	occ := empty()
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			cacheable = false
			continue
		}
		r := csv.NewReader(f)
		r.FieldsPerRecord = -1
		header, err := r.Read()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				cacheable = false
			}
			_ = f.Close()
			continue
		}
		snCol, mac1Col, mac2Col, resCol, stageAfterCol, certCol := -1, -1, -1, -1, -1, -1
		for i, col := range header {
			switch strings.TrimSpace(strings.TrimPrefix(col, "\uFEFF")) {
			case "device_sn":
				snCol = i
			case "mac1":
				mac1Col = i
			case "mac2":
				mac2Col = i
			case "result":
				resCol = i
			case "stage_after":
				stageAfterCol = i
			case "cert_sn":
				certCol = i
			}
		}
		if snCol < 0 || resCol < 0 {
			_ = f.Close()
			continue
		}
		for {
			rec, err := r.Read()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					cacheable = false
				}
				break
			}
			if snCol >= len(rec) || resCol >= len(rec) {
				continue
			}
			sn := normalizeSN(rec[snCol])
			res := strings.ToUpper(strings.TrimSpace(rec[resCol]))
			stageAfter := ""
			if stageAfterCol >= 0 && stageAfterCol < len(rec) {
				stageAfter = strings.TrimSpace(rec[stageAfterCol])
			}
			certSN := ""
			if certCol >= 0 && certCol < len(rec) {
				certSN = strings.TrimSpace(rec[certCol])
			}
			mac1 := ""
			if mac1Col >= 0 && mac1Col < len(rec) {
				mac1 = strings.ToLower(strings.TrimSpace(rec[mac1Col]))
			}
			mac2 := ""
			if mac2Col >= 0 && mac2Col < len(rec) {
				mac2 = strings.ToLower(strings.TrimSpace(rec[mac2Col]))
			}

			occupiedByPass := res == "PASS" && (stageAfter == "pcba-pass" || stageAfter == "shipped" || certSN != "")
			occupiedByWrittenPCBA := stageAfter == "pcba"
			if sn != "" && (occupiedByPass || occupiedByWrittenPCBA) {
				if existing, exists := occ.usedSNs[sn]; !exists || existing == "" {
					occ.usedSNs[sn] = certSN
				}
				if mac1 != "" {
					occ.usedMACs[mac1] = sn
				}
				if mac2 != "" {
					occ.usedMACs[mac2] = sn
				}
			}
		}
		_ = f.Close()
	}
	if cacheable {
		ledgerScanMu.Lock()
		ledgerScanCache[cleanDir] = ledgerScanCacheEntry{fingerprint: fp, data: cloneLedgerOccupied(occ)}
		ledgerScanMu.Unlock()
	}
	return occ
}

func cloneLedgerOccupied(src ledgerOccupied) ledgerOccupied {
	out := ledgerOccupied{
		usedSNs:  make(map[string]string, len(src.usedSNs)),
		usedMACs: make(map[string]string, len(src.usedMACs)),
	}
	for k, v := range src.usedSNs {
		out.usedSNs[k] = v
	}
	for k, v := range src.usedMACs {
		out.usedMACs[k] = v
	}
	return out
}

func scanUsedLedgerSNs(dir string) map[string]string {
	return scanUsedLedger(dir).usedSNs
}

// ImportCSV 解析、核重历史台账并原子保存新号池。
func (s *Store) ImportCSV(sourceName, rawCSV string) (ImportResult, error) {
	entries, err := ParseCSV(rawCSV)
	if err != nil {
		return ImportResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowUTC()
	usedLedger := scanUsedLedger(s.Dir).usedSNs
	alreadyUsed := 0
	for i := range entries {
		if certSN, ok := usedLedger[entries[i].SN]; ok {
			entries[i].Status = StatusUsed
			entries[i].CertSN = certSN
			if certSN != "" {
				entries[i].Note = "历史台账已签发"
			} else {
				entries[i].Note = "历史台账已写板"
			}
			alreadyUsed++
		}
	}
	name := strings.TrimSpace(sourceName)
	if name == "" {
		name = "uploaded-pool.csv"
	}
	next := Snapshot{
		SourceName: name,
		ImportedAt: now,
		UpdatedAt:  now,
		Entries:    entries,
	}
	if err := s.saveLocked(next); err != nil {
		return ImportResult{}, err
	}
	s.snap = next
	return ImportResult{
		SourceName:  name,
		Total:       len(entries),
		Pending:     len(entries) - alreadyUsed,
		AlreadyUsed: alreadyUsed,
	}, nil
}

// ImportFileIfEmpty 仅在当前尚无持久化号池时自动导入 YAML 配置的 pool_file。
func (s *Store) ImportFileIfEmpty(path string) (ImportResult, bool, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return ImportResult{}, false, nil
	}
	if s.Loaded() {
		return ImportResult{}, false, nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return ImportResult{}, false, fmt.Errorf("读取配置号池文件 %s 失败: %w", p, err)
	}
	res, err := s.ImportCSV(filepath.Base(p), string(raw))
	return res, err == nil, err
}

// SummaryFor 返回按当前板型精确匹配（mac_count / board / sn_prefix / 保留身份）后的号池摘要。
func (s *Store) SummaryFor(q MatchQuery) Summary {
	if s == nil {
		return Summary{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.snap.Entries) == 0 {
		return Summary{}
	}
	out := Summary{
		Loaded:     true,
		SourceName: s.snap.SourceName,
		ImportedAt: s.snap.ImportedAt,
		Total:      len(s.snap.Entries),
	}
	for _, e := range s.snap.Entries {
		switch e.Status {
		case StatusPending:
			out.Pending++
		case StatusReserved:
			out.Reserved++
		case StatusUsed:
			out.Used++
		case StatusSkipped:
			out.Skipped++
		}
	}

	next, notice := s.pickForBoardLocked(q)
	if next != nil {
		cp := *next
		out.NextEntry = &cp
	}
	out.NextNotice = notice

	for _, e := range s.snap.Entries {
		if e.Status == StatusPending || e.Status == StatusReserved {
			out.Preview = append(out.Preview, e)
			if len(out.Preview) >= 8 {
				break
			}
		}
	}
	return out
}

// Summary 保留便捷调用接口，内部委托给精确匹配的 SummaryFor。
func (s *Store) Summary(boardSN, chipSerial string, macCount int) Summary {
	return s.SummaryFor(MatchQuery{
		BoardSN:    boardSN,
		ChipSerial: chipSerial,
		MACCount:   macCount,
	})
}

func entryMatchesBoardConstraints(e Entry, macCount int, boardName, snPrefix string) (bool, string) {
	// 精确匹配网口数：1-MAC 板绝不取 2-MAC 行，2-MAC 板绝不取 1-MAC 行
	if macCount == 1 && e.MAC2 != "" {
		return false, fmt.Sprintf("条目 %s 含 MAC2，禁止分配给单网口板型", e.SN)
	}
	if macCount >= 2 && e.MAC2 == "" {
		return false, fmt.Sprintf("条目 %s 缺少 MAC2，无法匹配双网口板型", e.SN)
	}
	if tb := strings.TrimSpace(e.TargetBoard); tb != "" && strings.TrimSpace(boardName) != "" && !strings.EqualFold(tb, strings.TrimSpace(boardName)) {
		return false, fmt.Sprintf("条目 %s 归属板型 %q，与当前主板 %q 不匹配（防混板拦截）", e.SN, tb, boardName)
	}
	if pfx := strings.ToUpper(strings.TrimSpace(snPrefix)); pfx != "" && !strings.HasPrefix(normalizeSN(e.SN), pfx) {
		return false, fmt.Sprintf("条目 %s 不符合当前板型 SN 前缀 %q（防混板拦截）", e.SN, pfx)
	}
	return true, ""
}

func sameReservedOwner(e Entry, chip, ip, bootNonce string) bool {
	if e.ReservedChipSerial != "" {
		return chip != "" && e.ReservedChipSerial == chip
	}
	// 无芯片号时：一旦记录了 ReservedBootNonce 则严格按 BootNonce 鉴权，绝不用相同 IP 绕过防抢号
	if e.ReservedBootNonce != "" {
		return bootNonce != "" && e.ReservedBootNonce == bootNonce
	}
	if e.ReservedIP != "" {
		return ip != "" && e.ReservedIP == ip
	}
	return false
}

func (s *Store) pickForBoardLocked(q MatchQuery) (*Entry, string) {
	boardSN := normalizeSN(q.BoardSN)
	chipSerial := strings.TrimSpace(q.ChipSerial)
	boardName := strings.TrimSpace(q.BoardName)
	snPrefix := strings.ToUpper(strings.TrimSpace(q.SNPrefix))
	macCount := q.MACCount
	if macCount <= 0 {
		// 未接入主板或尚未拿到能力时不盲目猜双网口
		return nil, "等待主板接入并上报网口能力后自动匹配号池条目"
	}

	// 1. 主板已写 SN（如 stage=pcba 断网续签或返修重测）：精确回填号池中同一条记录并核对防混板约束
	if boardSN != "" {
		for i := range s.snap.Entries {
			if normalizeSN(s.snap.Entries[i].SN) == boardSN {
				e := &s.snap.Entries[i]
				if ok, reason := entryMatchesBoardConstraints(*e, macCount, boardName, snPrefix); !ok {
					return nil, reason
				}
				if e.Status == StatusUsed {
					return e, "已自动匹配主板当前 SN（返修复用原号）"
				}
				return e, "已自动匹配主板当前 SN（断网续办复用原号）"
			}
		}
		return nil, fmt.Sprintf("主板已有 SN=%s，但不在当前导入的号池中，请核对号池或切换扫码模式", boardSN)
	}

	// 2. 空板但同一主板身份（chip_serial 或无芯片号时的 boot_nonce/IP）有未结案保留条目：优先恢复防跳号
	for i := range s.snap.Entries {
		e := &s.snap.Entries[i]
		if e.Status != StatusReserved {
			continue
		}
		if !sameReservedOwner(*e, chipSerial, strings.TrimSpace(q.IP), strings.TrimSpace(q.BootNonce)) {
			continue
		}
		if ok, _ := entryMatchesBoardConstraints(*e, macCount, boardName, snPrefix); !ok {
			continue
		}
		return e, "已自动恢复本主板上次未完成的保留号码"
	}

	// 3. 取下一条精确匹配网口数、板型与 SN 前缀的 pending 条目
	for i := range s.snap.Entries {
		e := &s.snap.Entries[i]
		if e.Status != StatusPending {
			continue
		}
		if ok, _ := entryMatchesBoardConstraints(*e, macCount, boardName, snPrefix); !ok {
			continue
		}
		return e, ""
	}
	if macCount == 1 {
		return nil, "号池中已无匹配单网口/当前板型的可用号码（单网口板禁止消费含 MAC2 的双网口条目）"
	}
	return nil, "号池中已无匹配双网口/当前板型的可用号码（需含 MAC1 与 MAC2）"
}

// ReserveWithCheck 在向主板写号前原子校验网口数、板型/前缀、MAC 全量一致与防抢号规则并落盘。
func (s *Store) ReserveWithCheck(req ReserveRequest) error {
	if s == nil {
		return fmt.Errorf("%w: 号池未初始化", ErrConflict)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	sn := normalizeSN(req.SN)
	idx := s.findIndexLocked(sn)
	if idx < 0 {
		return fmt.Errorf("%w: SN=%s 不在当前号池中", ErrConflict, sn)
	}
	e := &s.snap.Entries[idx]

	// 强制精确校验 MAC1 与 MAC2（包括单网口 mac2="" 不得匹配含 MAC2 的双网口行）
	wantM1 := strings.ToLower(strings.TrimSpace(req.MAC1))
	wantM2 := strings.ToLower(strings.TrimSpace(req.MAC2))
	if e.MAC1 != wantM1 || e.MAC2 != wantM2 {
		return fmt.Errorf("%w: 提交的 MAC（%s / %s）与号池条目（SN=%s：%s / %s）不一致，禁止混板写号",
			ErrConflict, wantM1, wantM2, sn, e.MAC1, e.MAC2)
	}
	if req.MACCount > 0 {
		if ok, reason := entryMatchesBoardConstraints(*e, req.MACCount, req.BoardName, req.SNPrefix); !ok {
			return fmt.Errorf("%w: %s", ErrConflict, reason)
		}
	} else if ok, reason := entryMatchesBoardConstraints(*e, 0, req.BoardName, req.SNPrefix); !ok {
		return fmt.Errorf("%w: %s", ErrConflict, reason)
	}

	chip := strings.TrimSpace(req.ChipSerial)
	ip := strings.TrimSpace(req.IP)
	nonce := strings.TrimSpace(req.BootNonce)

	switch e.Status {
	case StatusPending:
		// 正常锁定
	case StatusReserved:
		if !sameReservedOwner(*e, chip, ip, nonce) && !req.AllowReuseUsed {
			return fmt.Errorf("%w: SN=%s 已被另一块主板保留（chip=%q ip=%q），禁止抢号", ErrConflict, sn, e.ReservedChipSerial, e.ReservedIP)
		}
	case StatusUsed:
		if !req.AllowReuseUsed {
			return fmt.Errorf("%w: SN=%s 已标记使用，严禁重复写号", ErrConflict, sn)
		}
		// 返修同板续办（主板 stage=pcba 且已有同 SN）：允许复用并重新进入 reserved
	case StatusSkipped:
		return fmt.Errorf("%w: SN=%s 已被手动跳过，禁止写号", ErrConflict, sn)
	default:
		return fmt.Errorf("%w: SN=%s 当前状态异常（%s）", ErrConflict, sn, e.Status)
	}

	next := cloneSnapshot(s.snap)
	ne := &next.Entries[idx]
	ne.Status = StatusReserved
	ne.ReservedAtUTC = s.nowUTC()
	ne.ReservedChipSerial = chip
	ne.ReservedIP = ip
	ne.ReservedBootNonce = nonce
	next.UpdatedAt = s.nowUTC()
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.snap = next
	return nil
}

// Reserve 保留便捷签名，全量比对 MAC1/MAC2 并执行 fail-closed 防抢号。
func (s *Store) Reserve(sn, mac1, mac2, chipSerial, ip, bootNonce string) error {
	macCount := 1
	if strings.TrimSpace(mac2) != "" {
		macCount = 2
	}
	return s.ReserveWithCheck(ReserveRequest{
		SN:         sn,
		MAC1:       mac1,
		MAC2:       mac2,
		MACCount:   macCount,
		ChipSerial: chipSerial,
		IP:         ip,
		BootNonce:  bootNonce,
	})
}

// CheckScanIdentity 扫码模式写号前的防重号与防重 MAC 检查（fail-closed）：
// 1. 号池中已用、已跳过或被其他板保留的 SN 拒绝（chip_serial=="" 时按 boot_nonce/IP fail-closed）；
// 2. 历史台账中已通过或已落板（stage_after=="pcba"）的 SN、MAC1、MAC2 一律拒绝。
func (s *Store) CheckScanIdentity(sn, mac1, mac2, chipSerial, ip, bootNonce string) error {
	return s.CheckScanIdentityWithExempt(sn, mac1, mac2, "", chipSerial, ip, bootNonce)
}

// CheckScanIdentityWithExempt 支持传入同板返修/续办豁免 SN（exemptSN）：
// 当操作员分两步「先扫 SN、再扫 MAC」处理已落板主板时，单独扫 MAC 允许复用该主板自身在台账中登记的 MAC。
func (s *Store) CheckScanIdentityWithExempt(sn, mac1, mac2, exemptSN, chipSerial, ip, bootNonce string) error {
	if s == nil {
		return nil
	}
	sn = normalizeSN(sn)
	exemptSN = normalizeSN(exemptSN)
	m1 := strings.ToLower(strings.TrimSpace(mac1))
	m2 := strings.ToLower(strings.TrimSpace(mac2))

	if sn != "" {
		s.mu.Lock()
		idx := s.findIndexLocked(sn)
		var entry Entry
		if idx >= 0 {
			entry = s.snap.Entries[idx]
		}
		s.mu.Unlock()

		if idx >= 0 {
			switch entry.Status {
			case StatusUsed:
				return fmt.Errorf("SN %s 在号池中已标记使用，严禁重复写号", sn)
			case StatusSkipped:
				return fmt.Errorf("SN %s 已在号池中手动跳过，禁止写号", sn)
			case StatusReserved:
				if !sameReservedOwner(entry, strings.TrimSpace(chipSerial), strings.TrimSpace(ip), strings.TrimSpace(bootNonce)) {
					return fmt.Errorf("SN %s 已被另一块主板（chip=%q ip=%q）保留，禁止重复分配", sn, entry.ReservedChipSerial, entry.ReservedIP)
				}
			}
		}
	}

	occ := scanUsedLedger(s.Dir)
	if sn != "" {
		if certSN, used := occ.usedSNs[sn]; used {
			if certSN != "" {
				return fmt.Errorf("SN %s 在历史台账中已写号通过（证书 %s），严禁重复写号", sn, certSN)
			}
			return fmt.Errorf("SN %s 在历史台账中已落板占用，严禁重复写号", sn)
		}
	}
	macOwnerExempt := sn
	if macOwnerExempt == "" {
		macOwnerExempt = exemptSN
	}
	for _, mac := range []string{m1, m2} {
		if mac == "" {
			continue
		}
		if ownerSN, used := occ.usedMACs[mac]; used && (macOwnerExempt == "" || ownerSN != macOwnerExempt) {
			return fmt.Errorf("MAC %s 在历史台账中已被 SN %s 占用，严禁重复写号", mac, ownerSN)
		}
	}
	return nil
}

// CheckScanSN 保留兼容便捷入口（仅检查 SN，完整写号路径使用 CheckScanIdentity）。
func (s *Store) CheckScanSN(sn, chipSerial string) error {
	return s.CheckScanIdentity(sn, "", "", chipSerial, "", "")
}

// FindReservedBySN 查询号池中是否仍处于 reserved 状态的指定 SN（供三方对账检测使用）。
func (s *Store) FindReservedBySN(sn string) (Entry, bool) {
	if s == nil {
		return Entry{}, false
	}
	sn = normalizeSN(sn)
	if sn == "" {
		return Entry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.findIndexLocked(sn)
	if idx < 0 {
		return Entry{}, false
	}
	if s.snap.Entries[idx].Status != StatusReserved {
		return Entry{}, false
	}
	return s.snap.Entries[idx], true
}

// MarkUsed 写号与发证全部成功后将对应条目原子置为 used；若号池未加载或 SN 不在池中则静默返回 nil。
func (s *Store) MarkUsed(sn, certSN, boardName, operator string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	sn = normalizeSN(sn)
	idx := s.findIndexLocked(sn)
	if idx < 0 {
		return nil
	}
	next := cloneSnapshot(s.snap)
	ne := &next.Entries[idx]
	ne.Status = StatusUsed
	ne.UsedAtUTC = s.nowUTC()
	if strings.TrimSpace(certSN) != "" {
		ne.CertSN = strings.TrimSpace(certSN)
	}
	if strings.TrimSpace(boardName) != "" {
		ne.Board = strings.TrimSpace(boardName)
	}
	if strings.TrimSpace(operator) != "" {
		ne.Operator = strings.TrimSpace(operator)
	}
	next.UpdatedAt = s.nowUTC()
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.snap = next
	return nil
}

// Release 将已确认主板未落盘 SN 的 reserved 条目释放回 pending，避免浪费号码。
func (s *Store) Release(sn string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	sn = normalizeSN(sn)
	idx := s.findIndexLocked(sn)
	if idx < 0 {
		return fmt.Errorf("%w: SN=%s 不在当前号池中", ErrConflict, sn)
	}
	if s.snap.Entries[idx].Status != StatusReserved {
		return fmt.Errorf("%w: 仅允许释放 reserved 状态的号码（当前: %s）", ErrConflict, s.snap.Entries[idx].Status)
	}
	next := cloneSnapshot(s.snap)
	ne := &next.Entries[idx]
	ne.Status = StatusPending
	ne.ReservedAtUTC = ""
	ne.ReservedChipSerial = ""
	ne.ReservedIP = ""
	ne.ReservedBootNonce = ""
	next.UpdatedAt = s.nowUTC()
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.snap = next
	return nil
}

// Skip 手动跳过指定 pending 或 reserved 条目（如预印条码损毁）。
func (s *Store) Skip(sn, reason string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	sn = normalizeSN(sn)
	idx := s.findIndexLocked(sn)
	if idx < 0 {
		return fmt.Errorf("%w: SN=%s 不在当前号池中", ErrConflict, sn)
	}
	cur := s.snap.Entries[idx].Status
	if cur != StatusPending && cur != StatusReserved {
		return fmt.Errorf("%w: 仅允许跳过待用或保留号码（当前: %s）", ErrConflict, cur)
	}
	next := cloneSnapshot(s.snap)
	ne := &next.Entries[idx]
	ne.Status = StatusSkipped
	ne.Note = strings.TrimSpace(reason)
	if ne.Note == "" {
		ne.Note = "人工跳过"
	}
	next.UpdatedAt = s.nowUTC()
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.snap = next
	return nil
}

// Clear 清空当前号池并删除状态文件。
func (s *Store) Clear() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.Remove(s.statePath()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("清空号池状态文件失败: %w", err)
	}
	s.snap = Snapshot{}
	return nil
}

// ExportCSV 导出当前号池全量状态（带 UTF-8 BOM，方便 Excel 直接打开回传）。
func (s *Store) ExportCSV() (string, string, error) {
	if s == nil {
		return "", "", errors.New("号池未初始化")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.snap.Entries) == 0 {
		return "", "", errors.New("当前未导入号池")
	}
	var b strings.Builder
	b.WriteString("\uFEFF")
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"sn", "mac1", "mac2", "target_board", "status", "used_at_utc", "cert_sn", "board", "operator", "note"})
	for _, e := range s.snap.Entries {
		_ = w.Write([]string{e.SN, e.MAC1, e.MAC2, e.TargetBoard, e.Status, e.UsedAtUTC, e.CertSN, e.Board, e.Operator, e.Note})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return "", "", err
	}
	base := strings.TrimSuffix(filepath.Base(s.snap.SourceName), filepath.Ext(s.snap.SourceName))
	if base == "" {
		base = "identity-pool"
	}
	return base + "-status.csv", b.String(), nil
}

// TemplateCSV 返回标准号池 CSV 模板（支持可选第 4 列 board 防混板）。
func TemplateCSV() string {
	return "\uFEFF" +
		"# UMI 产测 SN/MAC 号池模板（单网口留空 mac2，双网口必填 mac1 与 mac2，可选第 4 列 board 防止混板误烧）\n" +
		"sn,mac1,mac2,board\n" +
		"UMI2026121400001,aa:bb:cc:dd:00:01,aa:bb:cc:dd:00:02,rv1126b-sata\n" +
		"UMI2026121400002,aa:bb:cc:dd:00:03,,rv1126b-ipc\n"
}

func normalizeSN(sn string) string {
	return strings.ToUpper(strings.TrimSpace(sn))
}

func (s *Store) findIndexLocked(sn string) int {
	want := normalizeSN(sn)
	for i := range s.snap.Entries {
		if normalizeSN(s.snap.Entries[i].SN) == want {
			return i
		}
	}
	return -1
}

func cloneSnapshot(src Snapshot) Snapshot {
	dst := src
	dst.Entries = append([]Entry(nil), src.Entries...)
	return dst
}

func (s *Store) saveLocked(snap Snapshot) error {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return fmt.Errorf("创建号池目录失败: %w", err)
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化号池状态失败: %w", err)
	}
	tmp, err := os.CreateTemp(s.Dir, ".identity-pool-*.tmp")
	if err != nil {
		return fmt.Errorf("创建号池临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("写入号池临时文件失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("同步号池临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("关闭号池临时文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, s.statePath()); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("原子替换号池状态文件失败: %w", err)
	}
	return nil
}
