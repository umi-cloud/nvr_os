package pool

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"factory-pc/internal/ledger"
)

func TestParseCSVValidationAndDeduplication(t *testing.T) {
	csvText := "\uFEFF# comment\nsn,mac1,mac2\n" +
		"UMI0000000000001,AA-BB-CC-DD-00-01,aabbccdd0002\n" +
		"UMI0000000000002,aa:bb:cc:dd:00:03,\n"
	entries, err := ParseCSV(csvText)
	if err != nil {
		t.Fatalf("ParseCSV valid failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("len=%d, want 2", len(entries))
	}
	if entries[0].MAC1 != "aa:bb:cc:dd:00:01" || entries[0].MAC2 != "aa:bb:cc:dd:00:02" {
		t.Fatalf("normalized MACs mismatch: %+v", entries[0])
	}
	if entries[1].MAC2 != "" {
		t.Fatalf("single NIC entry mac2=%q, want empty", entries[1].MAC2)
	}

	// 拒绝重复 SN
	if _, err := ParseCSV("sn,mac1\nUMI0000000000001,aa:bb:cc:dd:00:01\nUMI0000000000001,aa:bb:cc:dd:00:02\n"); err == nil {
		t.Fatal("duplicate SN should fail")
	}
	// 拒绝重复 MAC
	if _, err := ParseCSV("sn,mac1,mac2\nUMI0000000000001,aa:bb:cc:dd:00:01,aa:bb:cc:dd:00:02\nUMI0000000000002,aa:bb:cc:dd:00:02,aa:bb:cc:dd:00:03\n"); err == nil {
		t.Fatal("duplicate MAC across rows should fail")
	}
	// 拒绝组播 MAC
	if _, err := ParseCSV("sn,mac1\nUMI0000000000001,01:bb:cc:dd:00:01\n"); err == nil {
		t.Fatal("multicast MAC should fail")
	}
}

func TestPoolPersistenceLedgerDedupReserveAndRecovery(t *testing.T) {
	dir := t.TempDir()
	// 先写入一条历史台账，验证导入 CSV 时自动识别已使用 SN 防重发
	lw := &ledger.Writer{Dir: dir, Now: func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }}
	if _, err := lw.Append(ledger.Record{
		Station: "pcba", Board: "rv1126b-sata", DeviceSN: "UMI0000000000001",
		MAC1: "aa:bb:cc:dd:00:01", MAC2: "aa:bb:cc:dd:00:02", CertSN: "CERT001",
		StageAfter: "pcba-pass", Result: "PASS",
	}); err != nil {
		t.Fatalf("append ledger: %v", err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	res, err := st.ImportCSV("batch1.csv", "sn,mac1,mac2\n"+
		"UMI0000000000001,aa:bb:cc:dd:00:01,aa:bb:cc:dd:00:02\n"+
		"UMI0000000000002,aa:bb:cc:dd:00:03,aa:bb:cc:dd:00:04\n"+
		"UMI0000000000003,aa:bb:cc:dd:00:05,\n")
	if err != nil {
		t.Fatalf("ImportCSV: %v", err)
	}
	if res.Total != 3 || res.AlreadyUsed != 1 || res.Pending != 2 {
		t.Fatalf("ImportResult=%+v, want total=3 already_used=1 pending=2", res)
	}

	// 双网口板应跳过已用 0001，拿到 0002
	sum := st.Summary("", "CHIP-A", 2)
	if sum.NextEntry == nil || sum.NextEntry.SN != "UMI0000000000002" {
		t.Fatalf("NextEntry=%+v, want UMI0000000000002", sum.NextEntry)
	}

	// 保留给 CHIP-A 后，CHIP-B 严禁抢占 0002，且另一块双网口板因 0003 缺 MAC2 提示无双网口号
	if err := st.Reserve("UMI0000000000002", "aa:bb:cc:dd:00:03", "aa:bb:cc:dd:00:04", "CHIP-A", "192.168.10.2", "nonce-a"); err != nil {
		t.Fatalf("Reserve CHIP-A: %v", err)
	}
	if err := st.Reserve("UMI0000000000002", "aa:bb:cc:dd:00:03", "aa:bb:cc:dd:00:04", "CHIP-B", "192.168.10.3", "nonce-b"); !errors.Is(err, ErrConflict) {
		t.Fatalf("Reserve by different chip should conflict, got %v", err)
	}
	// 重启后重新 Open：CHIP-A 仍自动恢复自己的保留号码 0002；单网口板拿到 0003
	st2, err := Open(dir)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	sumA := st2.Summary("", "CHIP-A", 2)
	if sumA.NextEntry == nil || sumA.NextEntry.SN != "UMI0000000000002" {
		t.Fatalf("CHIP-A recovery got %+v, want 0002", sumA.NextEntry)
	}
	sumIPC := st2.Summary("", "CHIP-IPC", 1)
	if sumIPC.NextEntry == nil || sumIPC.NextEntry.SN != "UMI0000000000003" {
		t.Fatalf("IPC got %+v, want 0003", sumIPC.NextEntry)
	}
	// 断网续签（主板已有 SN=0002）精确匹配回原条目
	sumRetry := st2.Summary("UMI0000000000002", "CHIP-A", 2)
	if sumRetry.NextEntry == nil || sumRetry.NextEntry.SN != "UMI0000000000002" {
		t.Fatalf("boardSN retry got %+v, want 0002", sumRetry.NextEntry)
	}

	// 标记使用后严禁再次保留，且导出 CSV 含状态与证书号
	if err := st2.MarkUsed("UMI0000000000002", "CERT002", "rv1126b-sata", "op1"); err != nil {
		t.Fatalf("MarkUsed: %v", err)
	}
	if err := st2.Reserve("UMI0000000000002", "aa:bb:cc:dd:00:03", "aa:bb:cc:dd:00:04", "CHIP-A", "192.168.10.2", "nonce-a2"); !errors.Is(err, ErrConflict) {
		t.Fatalf("Reserve used entry should conflict, got %v", err)
	}
	fn, exported, err := st2.ExportCSV()
	if err != nil || fn != "batch1-status.csv" || !strings.Contains(exported, "UMI0000000000002,aa:bb:cc:dd:00:03,aa:bb:cc:dd:00:04,used") || !strings.Contains(exported, "CERT002") {
		t.Fatalf("ExportCSV unexpected: fn=%q err=%v\n%s", fn, err, exported)
	}

	// 验证持久化文件已生成且跳过/释放生效
	if _, err := os.Stat(filepath.Join(dir, stateFileName)); err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	if err := st2.Reserve("UMI0000000000003", "aa:bb:cc:dd:00:05", "", "CHIP-IPC", "192.168.10.4", "nonce-i"); err != nil {
		t.Fatalf("Reserve 0003: %v", err)
	}
	if err := st2.Release("UMI0000000000003"); err != nil {
		t.Fatalf("Release 0003: %v", err)
	}
	if err := st2.Skip("UMI0000000000003", "贴纸破损"); err != nil {
		t.Fatalf("Skip 0003: %v", err)
	}
	sumFinal := st2.Summary("", "CHIP-NEW", 1)
	if sumFinal.Pending != 0 || sumFinal.Skipped != 1 || sumFinal.Used != 2 {
		t.Fatalf("final summary=%+v, want pending=0 skipped=1 used=2", sumFinal)
	}
}

func TestCheckScanSN(t *testing.T) {
	dir := t.TempDir()
	lw := &ledger.Writer{Dir: dir, Location: time.UTC, Now: func() time.Time { return time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC) }}
	if _, err := lw.Append(ledger.Record{
		Station: "pcba", DeviceSN: "UMI0000000000900", CertSN: "CERT900",
		StageAfter: "pcba-pass", Result: "PASS",
	}); err != nil {
		t.Fatalf("append ledger: %v", err)
	}
	// 失败记录不算占号
	if _, err := lw.Append(ledger.Record{Station: "pcba", DeviceSN: "UMI0000000000901", Result: "FAIL"}); err != nil {
		t.Fatalf("append ledger: %v", err)
	}
	// 兼容历史台账中小写 SN
	if _, err := lw.Append(ledger.Record{
		Station: "pcba", DeviceSN: "umi0000000000902", CertSN: "CERT902",
		StageAfter: "pcba-pass", Result: "PASS",
	}); err != nil {
		t.Fatalf("append legacy lowercase ledger: %v", err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.ImportCSV("batch.csv", "sn,mac1\n"+
		"UMI0000000000001,aa:bb:cc:dd:00:01\n"+
		"UMI0000000000002,aa:bb:cc:dd:00:02\n"+
		"UMI0000000000003,aa:bb:cc:dd:00:03\n"+
		"UMI0000000000004,aa:bb:cc:dd:00:04\n"); err != nil {
		t.Fatalf("ImportCSV: %v", err)
	}
	if err := st.Reserve("UMI0000000000002", "aa:bb:cc:dd:00:02", "", "CHIP-A", "192.168.10.2", "nonce-a"); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := st.MarkUsed("UMI0000000000003", "CERT003", "rv1126b", "OP1"); err != nil {
		t.Fatalf("MarkUsed: %v", err)
	}
	if err := st.Skip("UMI0000000000004", "标签损坏"); err != nil {
		t.Fatalf("Skip: %v", err)
	}

	cases := []struct {
		sn, chip string
		blocked  bool
		reason   string
	}{
		{"UMI0000000000001", "CHIP-B", false, ""},
		{"UMI0000000000002", "CHIP-A", false, ""},
		{"UMI0000000000002", "CHIP-B", true, "另一块主板"},
		{"UMI0000000000003", "CHIP-B", true, "已标记使用"},
		{"umi0000000000003", "CHIP-B", true, "已标记使用"},
		{"UMI0000000000004", "CHIP-B", true, "手动跳过"},
		{"UMI0000000000900", "CHIP-B", true, "CERT900"},
		{"umi0000000000900", "CHIP-B", true, "CERT900"},
		{"UMI0000000000902", "CHIP-B", true, "CERT902"},
		{"umi0000000000902", "CHIP-B", true, "CERT902"},
		{"UMI0000000000901", "CHIP-B", false, ""},
		{"UMI0000000000999", "CHIP-B", false, ""},
	}
	for _, tc := range cases {
		err := st.CheckScanSN(tc.sn, tc.chip)
		if (err != nil) != tc.blocked {
			t.Fatalf("CheckScanSN(%s, %s) err=%v, blocked want %v", tc.sn, tc.chip, err, tc.blocked)
		}
		if err != nil && !strings.Contains(err.Error(), tc.reason) {
			t.Fatalf("CheckScanSN(%s) reason=%q, want contains %q", tc.sn, err.Error(), tc.reason)
		}
	}

	var nilStore *Store
	if err := nilStore.CheckScanSN("UMI0000000000900", "CHIP-B"); err != nil {
		t.Fatalf("nil store should skip check, got %v", err)
	}
}
