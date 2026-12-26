package ledger

import (
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Header 严格对齐 factory-test-pc-v3.md §3.2 的 17 个台账字段。
var Header = []string{
	"timestamp_utc",
	"station",
	"board",
	"os_family",
	"device_sn",
	"mac1",
	"mac2",
	"cert_sn",
	"cert_expires_at",
	"stage_before",
	"stage_after",
	"pcba_summary",
	"aging_minutes",
	"aging_max_temp_c",
	"result",
	"error_message",
	"operator",
}

// Record 为单条产测操作台账，严禁包含任何 factory_token 明文。
type Record struct {
	TimestampUTC  string
	Station       string
	Board         string
	OSFamily      string
	DeviceSN      string
	MAC1          string
	MAC2          string
	CertSN        string
	CertExpiresAt string
	StageBefore   string
	StageAfter    string
	PCBASummary   string
	AgingMinutes  int
	AgingMaxTempC int
	Result        string
	ErrorMessage  string
	Operator      string
}

// Writer 按日（factory-log-YYYYMMDD.csv）线程安全追加台账，并缓存当日汇总避免高频重复读盘。
type Writer struct {
	Dir string
	Now func() time.Time
	// Location 决定按哪个时区划分「当日」台账文件，默认本机时区；时间列仍写 UTC
	Location *time.Location
	mu       sync.Mutex

	cacheValid bool
	cachePath  string
	cacheMod   time.Time
	cacheSize  int64
	cacheMax   int
	cacheSum   TodaySummary
}

// CheckWritable 在触碰主板写操作前预检台账目录及当日 CSV 文件可写：
// 若当日台账已存在，直接以 O_WRONLY|O_APPEND 探测，提前拦截 Windows Excel 独占锁表。
func (w *Writer) CheckWritable() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	dir := w.Dir
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("台账目录不可创建/不可写（%s）: %w", dir, err)
	}
	probe, err := os.CreateTemp(dir, ".factory-ledger-probe-*")
	if err != nil {
		return fmt.Errorf("台账目录不可写（%s）: %w", dir, err)
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)

	todayPath := w.TodayFilePath()
	if _, err := os.Stat(todayPath); err == nil {
		f, oerr := os.OpenFile(todayPath, os.O_WRONLY|os.O_APPEND, 0o644)
		if oerr != nil {
			return fmt.Errorf("当日台账文件 %s 当前被占用或不可写（请先关闭 Excel 等程序再重试）: %w", filepath.Base(todayPath), oerr)
		}
		_ = f.Close()
	}
	return nil
}

// Append 追加一条台账；若传入 secretTokens，强制脱敏以兜底杜绝令牌泄露。
func (w *Writer) Append(rec Record, secretTokens ...string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	nowFn := w.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	if rec.TimestampUTC == "" {
		rec.TimestampUTC = now.Format(time.RFC3339)
	}
	for _, tok := range secretTokens {
		if tok = strings.TrimSpace(tok); tok != "" {
			rec.ErrorMessage = strings.ReplaceAll(rec.ErrorMessage, tok, "[REDACTED]")
			rec.PCBASummary = strings.ReplaceAll(rec.PCBASummary, tok, "[REDACTED]")
		}
	}

	dir := w.Dir
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建台账目录失败: %w", err)
	}
	filename := filepath.Join(dir, fmt.Sprintf("factory-log-%s.csv", w.localTime(now).Format("20060102")))
	needHeader := false
	if info, err := os.Stat(filename); os.IsNotExist(err) || (err == nil && info.Size() == 0) {
		needHeader = true
	}

	f, err := os.OpenFile(filename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", fmt.Errorf("打开台账文件失败: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	cw := csv.NewWriter(f)
	if needHeader {
		if err := cw.Write(Header); err != nil {
			return "", fmt.Errorf("写入台账表头失败: %w", err)
		}
	}
	agingMin := ""
	if rec.AgingMinutes > 0 {
		agingMin = strconv.Itoa(rec.AgingMinutes)
	}
	agingMaxT := ""
	if rec.AgingMaxTempC > 0 {
		agingMaxT = strconv.Itoa(rec.AgingMaxTempC)
	}
	row := []string{
		rec.TimestampUTC,
		rec.Station,
		rec.Board,
		rec.OSFamily,
		rec.DeviceSN,
		rec.MAC1,
		rec.MAC2,
		rec.CertSN,
		rec.CertExpiresAt,
		rec.StageBefore,
		rec.StageAfter,
		rec.PCBASummary,
		agingMin,
		agingMaxT,
		rec.Result,
		rec.ErrorMessage,
		rec.Operator,
	}
	if err := cw.Write(row); err != nil {
		return "", fmt.Errorf("写入台账记录失败: %w", err)
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return "", fmt.Errorf("刷新台账文件失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", fmt.Errorf("同步台账落盘失败: %w", err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("关闭台账文件失败: %w", err)
	}
	w.cacheValid = false
	return filename, nil
}

// RecentItem 为界面展示的精简当日台账条目。
type RecentItem struct {
	TimestampUTC string `json:"timestamp_utc"`
	Station      string `json:"station"`
	DeviceSN     string `json:"device_sn"`
	MAC1         string `json:"mac1"`
	MAC2         string `json:"mac2,omitempty"`
	Result       string `json:"result"`
	ErrorMessage string `json:"error_message,omitempty"`
	Operator     string `json:"operator,omitempty"`
}

// TodaySummary 为当日台账汇总与最近记录。
type TodaySummary struct {
	Date      string       `json:"date"`
	FilePath  string       `json:"file_path"`
	PassCount int          `json:"pass_count"`
	FailCount int          `json:"fail_count"`
	Recent    []RecentItem `json:"recent"`
}

// localTime 把时间换到台账时区：产线按本地日期交接班，按 UTC 分文件会让「今日记录」在北京时间 8 点清零。
func (w *Writer) localTime(t time.Time) time.Time {
	if w.Location != nil {
		return t.In(w.Location)
	}
	return t.Local()
}

// TodayFilePath 返回当日（台账时区）台账 CSV 路径。
func (w *Writer) TodayFilePath() string {
	nowFn := w.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	dir := w.Dir
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	return filepath.Join(dir, fmt.Sprintf("factory-log-%s.csv", w.localTime(nowFn()).Format("20060102")))
}

// ReadTodayFile 线程安全读取当日台账原始 CSV 字节及文件名。
func (w *Writer) ReadTodayFile() ([]byte, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fp := w.TodayFilePath()
	data, err := os.ReadFile(fp)
	return data, fp, err
}

func cloneTodaySummary(sum TodaySummary) TodaySummary {
	out := sum
	out.Recent = make([]RecentItem, len(sum.Recent))
	copy(out.Recent, sum.Recent)
	return out
}

// ReadTodaySummary 线程安全读取当日台账统计与最近 maxRecent 条记录（倒序，最新在前），
// 并按 (filepath, modTime, size) 缓存结果避免高频轮询重复读盘。
func (w *Writer) ReadTodaySummary(maxRecent int) TodaySummary {
	w.mu.Lock()
	defer w.mu.Unlock()

	if maxRecent <= 0 {
		maxRecent = 15
	}
	nowFn := w.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	dateStr := w.localTime(nowFn()).Format("2006-01-02")
	fp := w.TodayFilePath()
	sum := TodaySummary{
		Date:     dateStr,
		FilePath: fp,
		Recent:   []RecentItem{},
	}

	info, err := os.Stat(fp)
	if err != nil {
		w.cacheValid = false
		return sum
	}
	if w.cacheValid && w.cachePath == fp && w.cacheMax == maxRecent &&
		w.cacheSize == info.Size() && w.cacheMod.Equal(info.ModTime()) {
		return cloneTodaySummary(w.cacheSum)
	}

	f, err := os.Open(fp)
	if err != nil {
		return sum
	}
	defer func() { _ = f.Close() }()

	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1
	rows, err := cr.ReadAll()
	if err != nil || len(rows) <= 1 {
		w.cacheValid = true
		w.cachePath = fp
		w.cacheMod = info.ModTime()
		w.cacheSize = info.Size()
		w.cacheMax = maxRecent
		w.cacheSum = cloneTodaySummary(sum)
		return sum
	}

	var all []RecentItem
	for _, row := range rows[1:] {
		if len(row) < 15 {
			continue
		}
		item := RecentItem{
			TimestampUTC: row[0],
			Station:      row[1],
			DeviceSN:     strings.ToUpper(strings.TrimSpace(row[4])),
			MAC1:         row[5],
			MAC2:         row[6],
			Result:       row[14],
		}
		if len(row) > 15 {
			item.ErrorMessage = row[15]
		}
		if len(row) > 16 {
			item.Operator = row[16]
		}
		resUp := strings.ToUpper(strings.TrimSpace(item.Result))
		if resUp == "PASS" || resUp == "OK" || resUp == "SUCCESS" {
			sum.PassCount++
		} else {
			sum.FailCount++
		}
		all = append(all, item)
	}
	for i := len(all) - 1; i >= 0 && len(sum.Recent) < maxRecent; i-- {
		sum.Recent = append(sum.Recent, all[i])
	}

	w.cacheValid = true
	w.cachePath = fp
	w.cacheMod = info.ModTime()
	w.cacheSize = info.Size()
	w.cacheMax = maxRecent
	w.cacheSum = cloneTodaySummary(sum)
	return sum
}
