package pool

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestScanUsedLedgerSNsCacheAndUnreadableSafety(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "factory-log-20261223.csv")
	content := "device_sn,result,stage_after,cert_sn\nUMI0000000000501,PASS,pcba-pass,CERT-501\n"
	if err := os.WriteFile(csvPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. 首次扫描命中并写入缓存
	used := scanUsedLedgerSNs(dir)
	if used["UMI0000000000501"] != "CERT-501" {
		t.Fatalf("expected CERT-501, got %+v", used)
	}
	cleanDir := filepath.Clean(dir)
	ledgerScanMu.Lock()
	_, cached := ledgerScanCache[cleanDir]
	ledgerScanMu.Unlock()
	if !cached {
		t.Fatal("expected clean scan to be cached")
	}

	// 2. 删除所有台账文件后应清除旧缓存键
	if err := os.Remove(csvPath); err != nil {
		t.Fatal(err)
	}
	usedEmpty := scanUsedLedgerSNs(dir)
	if len(usedEmpty) != 0 {
		t.Fatalf("expected empty after remove, got %+v", usedEmpty)
	}
	ledgerScanMu.Lock()
	_, stillCached := ledgerScanCache[cleanDir]
	ledgerScanMu.Unlock()
	if stillCached {
		t.Fatal("expected cache entry deleted when no ledger files remain")
	}

	// 3. 文件不可读时（模拟 Windows Excel 锁定）绝不能把残缺结果写入缓存
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.WriteFile(csvPath, []byte(content), 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(csvPath, 0o644) }()
		_ = scanUsedLedgerSNs(dir)
		ledgerScanMu.Lock()
		_, poisoned := ledgerScanCache[cleanDir]
		ledgerScanMu.Unlock()
		if poisoned {
			t.Fatal("unreadable ledger CSV must NOT poison scan cache")
		}
	}
}
