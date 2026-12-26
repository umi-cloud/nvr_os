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

func TestParseCSVValidationBoardColAndDeduplication(t *testing.T) {
	csvText := "\uFEFF# comment\nsn,mac1,mac2,board\n" +
		"SZNVRN0000000001,AA-BB-CC-DD-00-01,aabbccdd0002,rv1126b-sata\n" +
		"SZNVRB0000000002,aa:bb:cc:dd:00:03,,rv1126b-ipc\n"
	entries, err := ParseCSV(csvText)
	if err != nil {
		t.Fatalf("ParseCSV valid failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("len=%d, want 2", len(entries))
	}
	if entries[0].MAC1 != "aa:bb:cc:dd:00:01" || entries[0].MAC2 != "aa:bb:cc:dd:00:02" || entries[0].TargetBoard != "rv1126b-sata" {
		t.Fatalf("entry 0 mismatch: %+v", entries[0])
	}
	if entries[1].MAC2 != "" || entries[1].TargetBoard != "rv1126b-ipc" {
		t.Fatalf("entry 1 mismatch: %+v", entries[1])
	}

	if _, err := ParseCSV("sn,mac1\nUMI0000000000001,aa:bb:cc:dd:00:01\nUMI0000000000001,aa:bb:cc:dd:00:02\n"); err == nil {
		t.Fatal("duplicate SN should fail")
	}
	if _, err := ParseCSV("sn,mac1,mac2\nUMI0000000000001,aa:bb:cc:dd:00:01,aa:bb:cc:dd:00:02\nUMI0000000000002,aa:bb:cc:dd:00:02,aa:bb:cc:dd:00:03\n"); err == nil {
		t.Fatal("duplicate MAC across rows should fail")
	}
	if _, err := ParseCSV("sn,mac1\nUMI0000000000001,01:bb:cc:dd:00:01\n"); err == nil {
		t.Fatal("multicast MAC should fail")
	}
}

// P0-1 回归：精确 mac_count 匹配 + board 列 + sn_prefix 防混板（单网口 IPC 绝不能消费双网口 NVR 行）。
func TestPoolMixBoardPreventionExactMACCountAndPrefix(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.ImportCSV("mixed.csv", "sn,mac1,mac2,board\n"+
		"SZNVRN0000000001,aa:bb:cc:dd:01:01,aa:bb:cc:dd:01:02,rv1126b-sata\n"+
		"SZNVRB0000000002,aa:bb:cc:dd:02:01,,rv1126b-ipc\n")
	if err != nil {
		t.Fatal(err)
	}

	// 单网口 IPC 必须跳过 2-MAC 行 0001，精准命中 1-MAC 行 0002
	sumIPC := st.SummaryFor(MatchQuery{BoardName: "rv1126b-ipc", SNPrefix: "SZNVRB", MACCount: 1, ChipSerial: "CHIP-I"})
	if sumIPC.NextEntry == nil || sumIPC.NextEntry.SN != "SZNVRB0000000002" {
		t.Fatalf("1-MAC IPC must skip 2-MAC row and pick 0002, got %+v", sumIPC.NextEntry)
	}
	// 单网口 IPC 硬传 2-MAC 行的 SN + mac2="" 试图 Reserve -> 必须 409 ErrConflict
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000001", MAC1: "aa:bb:cc:dd:01:01", MAC2: "", MACCount: 1, BoardName: "rv1126b-ipc",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("1-MAC board reserving 2-MAC entry must fail with ErrConflict, got %v", err)
	}
	// 板型不匹配必须拦截
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000001", MAC1: "aa:bb:cc:dd:01:01", MAC2: "aa:bb:cc:dd:01:02", MACCount: 2, BoardName: "other-board",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched TargetBoard must fail with ErrConflict, got %v", err)
	}
	// sn_prefix 不匹配必须拦截
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000001", MAC1: "aa:bb:cc:dd:01:01", MAC2: "aa:bb:cc:dd:01:02", MACCount: 2, BoardName: "rv1126b-sata", SNPrefix: "WRONGP",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched SNPrefix must fail with ErrConflict, got %v", err)
	}
}

// P0-2 回归：stage_after=pcba 断网占号、MAC 查重、chip_serial=="" fail-closed 防抢号、返修复用 StatusUsed。
func TestPoolReconciliationFailClosedAndReworkReuse(t *testing.T) {
	dir := t.TempDir()
	lw := &ledger.Writer{Dir: dir, Location: time.UTC, Now: func() time.Time { return time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC) }}
	// 1. 写板后发证断网失败记录（result=FAIL 但 stage_after=pcba）：SN 与 MAC 必须被视作已占用
	if _, err := lw.Append(ledger.Record{
		Station: "pcba", DeviceSN: "SZNVRN0000000090", MAC1: "02:aa:bb:cc:90:01", MAC2: "02:aa:bb:cc:90:02",
		StageBefore: "<empty>", StageAfter: "pcba", Result: "FAIL", ErrorMessage: "pki timeout",
	}); err != nil {
		t.Fatal(err)
	}
	// 未落板的普通 FAIL（stage_after=""）不占号
	if _, err := lw.Append(ledger.Record{
		Station: "pcba", DeviceSN: "SZNVRN0000000091", MAC1: "02:aa:bb:cc:91:01",
		StageBefore: "<empty>", StageAfter: "", Result: "FAIL",
	}); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.ImportCSV("b.csv", "sn,mac1,mac2\n"+
		"SZNVRN0000000090,02:aa:bb:cc:90:01,02:aa:bb:cc:90:02\n"+
		"SZNVRN0000000092,02:aa:bb:cc:92:01,02:aa:bb:cc:92:02\n")
	if err != nil {
		t.Fatal(err)
	}
	if res.AlreadyUsed != 1 || res.Pending != 1 {
		t.Fatalf("stage_after=pcba must mark 0090 already used on import: %+v", res)
	}

	// 扫码 MAC 查重拦截（新 SN 撞用 0090 的历史 MAC2）
	if err := st.CheckScanIdentity("SZNVRN0000000999", "02:aa:bb:cc:99:01", "02:aa:bb:cc:90:02", "CHIP-X", "192.168.10.9", "n9"); err == nil || !strings.Contains(err.Error(), "MAC") {
		t.Fatalf("duplicate historical MAC must be blocked, got %v", err)
	}
	// 普通未落板 FAIL 0091 不拦截
	if err := st.CheckScanIdentity("SZNVRN0000000091", "02:aa:bb:cc:91:01", "", "CHIP-X", "192.168.10.9", "n9"); err != nil {
		t.Fatalf("unwritten FAIL SN 0091 should not be blocked, got %v", err)
	}

	// chip_serial=="" 保留后，另一块无 chip_serial 的陌生板（不同 IP 与 boot_nonce）必须 fail-closed 拦截
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000092", MAC1: "02:aa:bb:cc:92:01", MAC2: "02:aa:bb:cc:92:02",
		MACCount: 2, ChipSerial: "", IP: "192.168.10.20", BootNonce: "nonce-20",
	}); err != nil {
		t.Fatalf("reserve without chip_serial failed: %v", err)
	}
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000092", MAC1: "02:aa:bb:cc:92:01", MAC2: "02:aa:bb:cc:92:02",
		MACCount: 2, ChipSerial: "", IP: "192.168.10.21", BootNonce: "nonce-21",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("different board with empty chip_serial must fail-closed, got %v", err)
	}
	// 同 IP/同 boot_nonce 允许续办
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000092", MAC1: "02:aa:bb:cc:92:01", MAC2: "02:aa:bb:cc:92:02",
		MACCount: 2, ChipSerial: "", IP: "192.168.10.20", BootNonce: "nonce-20",
	}); err != nil {
		t.Fatalf("same board empty chip_serial retry should succeed, got %v", err)
	}

	// 返修同板复用 StatusUsed：AllowReuseUsed=false 拒绝，AllowReuseUsed=true 放行
	if err := st.MarkUsed("SZNVRN0000000092", "CERT92", "rv1126b-sata", "op1"); err != nil {
		t.Fatal(err)
	}
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000092", MAC1: "02:aa:bb:cc:92:01", MAC2: "02:aa:bb:cc:92:02",
		MACCount: 2, AllowReuseUsed: false,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("used entry without AllowReuseUsed must conflict, got %v", err)
	}
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000092", MAC1: "02:aa:bb:cc:92:01", MAC2: "02:aa:bb:cc:92:02",
		MACCount: 2, AllowReuseUsed: true, ChipSerial: "CHIP-REWORK",
	}); err != nil {
		t.Fatalf("rework same-board reuse of StatusUsed must succeed, got %v", err)
	}
}

func TestPoolPersistenceExportAndLifecycle(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportCSV("batch1.csv", "sn,mac1,mac2\n"+
		"UMI0000000000002,aa:bb:cc:dd:00:03,aa:bb:cc:dd:00:04\n"+
		"UMI0000000000003,aa:bb:cc:dd:00:05,\n"); err != nil {
		t.Fatal(err)
	}
	if err := st.Reserve("UMI0000000000002", "aa:bb:cc:dd:00:03", "aa:bb:cc:dd:00:04", "CHIP-A", "192.168.10.2", "nonce-a"); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.FindReservedBySN("UMI0000000000002"); !ok {
		t.Fatal("expected FindReservedBySN to find reserved 0002")
	}
	if err := st.MarkUsed("UMI0000000000002", "CERT002", "rv1126b-sata", "op1"); err != nil {
		t.Fatal(err)
	}
	fn, exported, err := st.ExportCSV()
	if err != nil || fn != "batch1-status.csv" || !strings.Contains(exported, "UMI0000000000002,aa:bb:cc:dd:00:03,aa:bb:cc:dd:00:04,,used") || !strings.Contains(exported, "CERT002") {
		t.Fatalf("ExportCSV unexpected: fn=%q err=%v\n%s", fn, err, exported)
	}
	if _, err := os.Stat(filepath.Join(dir, stateFileName)); err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	if err := st.Reserve("UMI0000000000003", "aa:bb:cc:dd:00:05", "", "CHIP-IPC", "192.168.10.4", "nonce-i"); err != nil {
		t.Fatal(err)
	}
	if err := st.Release("UMI0000000000003"); err != nil {
		t.Fatal(err)
	}
	if err := st.Skip("UMI0000000000003", "贴纸破损"); err != nil {
		t.Fatal(err)
	}
	sumFinal := st.Summary("", "CHIP-NEW", 1)
	if sumFinal.Pending != 0 || sumFinal.Skipped != 1 || sumFinal.Used != 1 {
		t.Fatalf("final summary=%+v, want pending=0 skipped=1 used=1", sumFinal)
	}
}

func TestSameReservedOwnerBootNonceStrictAndAllowReuseAndExemptMAC(t *testing.T) {
	dir := t.TempDir()
	// 写入一条历史台账记录用于 MAC 查重与同板 2 步扫码豁免校验
	lw := &ledger.Writer{Dir: dir}
	if _, err := lw.Append(ledger.Record{
		Station: "pcba", Board: "rv1126b-sata", DeviceSN: "SZNVRN0000000001",
		MAC1: "02:aa:bb:cc:01:01", MAC2: "02:aa:bb:cc:01:02", StageAfter: "pcba", Result: "FAIL",
	}); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportCSV("pool.csv", "sn,mac1,mac2\n"+
		"SZNVRN0000000002,02:aa:bb:cc:02:01,02:aa:bb:cc:02:02\n"); err != nil {
		t.Fatal(err)
	}

	// P1-10：有 ReservedBootNonce 时不得用相同 IP 绕过防抢号
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000002", MAC1: "02:aa:bb:cc:02:01", MAC2: "02:aa:bb:cc:02:02",
		MACCount: 2, ChipSerial: "", IP: "10.0.0.88", BootNonce: "nonce-A",
	}); err != nil {
		t.Fatalf("reserve with boot_nonce failed: %v", err)
	}
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000002", MAC1: "02:aa:bb:cc:02:01", MAC2: "02:aa:bb:cc:02:02",
		MACCount: 2, ChipSerial: "", IP: "10.0.0.88", BootNonce: "nonce-B",
	}); err == nil {
		t.Fatal("same IP with different boot_nonce must NOT bypass reservation guard")
	}
	// P1-10：AllowReuseUsed 在 StatusReserved 下也放行同板续办
	if err := st.ReserveWithCheck(ReserveRequest{
		SN: "SZNVRN0000000002", MAC1: "02:aa:bb:cc:02:01", MAC2: "02:aa:bb:cc:02:02",
		MACCount: 2, ChipSerial: "", IP: "10.0.0.88", BootNonce: "nonce-B",
		AllowReuseUsed: true,
	}); err != nil {
		t.Fatalf("same-board rework AllowReuseUsed must succeed on StatusReserved: %v", err)
	}

	// P1-11：分步扫码（第 2 步单独扫 MAC）传入 exemptSN 允许复用本板历史 MAC，不同板仍拒绝
	if err := st.CheckScanIdentityWithExempt("", "02:aa:bb:cc:01:01", "", "SZNVRN0000000001", "chip-1", "10.0.0.1", "nonce-1"); err != nil {
		t.Fatalf("2-step scan MAC with matching exemptSN must be allowed, got: %v", err)
	}
	if err := st.CheckScanIdentityWithExempt("", "02:aa:bb:cc:01:01", "", "SZNVRN0000000099", "chip-other", "10.0.0.5", "nonce-5"); err == nil {
		t.Fatal("2-step scan MAC with non-matching exemptSN must still be rejected")
	}
}
