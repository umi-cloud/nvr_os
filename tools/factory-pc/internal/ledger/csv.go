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

// Writer 按日（factory-log-YYYYMMDD.csv）线程安全追加台账。
type Writer struct {
	Dir string
	Now func() time.Time
	mu  sync.Mutex
}

// CheckWritable 在触碰主板写操作前预检台账目录可写，避免写完板端才发现磁盘不可写。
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
	filename := filepath.Join(dir, fmt.Sprintf("factory-log-%s.csv", now.Format("20060102")))
	needHeader := false
	if info, err := os.Stat(filename); os.IsNotExist(err) || (err == nil && info.Size() == 0) {
		needHeader = true
	}

	f, err := os.OpenFile(filename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", fmt.Errorf("打开台账文件失败: %w", err)
	}
	defer f.Close()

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
	return filename, nil
}
