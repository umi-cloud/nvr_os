package ledger

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestReadTodaySummaryConcurrentAndCache(t *testing.T) {
	dir := t.TempDir()
	fixedNow := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	w := &Writer{
		Dir: dir,
		Now: func() time.Time { return fixedNow },
	}

	if _, err := w.Append(Record{
		Station:  "pcba",
		DeviceSN: "UMI0000000000001",
		MAC1:     "02:aa:bb:cc:dd:01",
		Result:   "PASS",
		Operator: "OP1",
	}); err != nil {
		t.Fatalf("Append 1: %v", err)
	}

	// 首次读取 + 缓存命中返回独立拷贝（修改返回值不得污染缓存）
	sum1 := w.ReadTodaySummary(10)
	if sum1.PassCount != 1 || sum1.FailCount != 0 {
		t.Fatalf("unexpected sum1: %+v", sum1)
	}
	sum1.Recent[0].DeviceSN = "MUTATED"

	sum2 := w.ReadTodaySummary(10)
	if sum2.Recent[0].DeviceSN != "UMI0000000000001" {
		t.Fatalf("cache copy isolation broken: sum2=%+v", sum2)
	}

	// 并发写入与读取在 -race 下必须无竞争，且缓存随 Append 失效更新
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := w.Append(Record{
				Station:  "pcba",
				DeviceSN: fmt.Sprintf("UMI00000000000%02d", i+2),
				MAC1:     "02:aa:bb:cc:dd:02",
				Result:   "PASS",
			})
			if err != nil {
				t.Errorf("concurrent Append: %v", err)
			}
		}()
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = w.ReadTodaySummary(15)
			_, _, _ = w.ReadTodayFile()
		}()
	}
	wg.Wait()

	sumFinal := w.ReadTodaySummary(15)
	if sumFinal.PassCount != 7 {
		t.Fatalf("expected 7 passed records after concurrent writes, got pass=%d", sumFinal.PassCount)
	}
}

// 台账按本地日期分文件：北京时间 12-14 07:30（UTC 12-13 23:30）应落入 20261214，时间列仍写 UTC。
func TestAppendUsesLocalDate(t *testing.T) {
	dir := t.TempDir()
	utcNow := time.Date(2026, 12, 13, 23, 30, 0, 0, time.UTC)
	w := &Writer{
		Dir:      dir,
		Now:      func() time.Time { return utcNow },
		Location: time.FixedZone("CST", 8*3600),
	}
	path, err := w.Append(Record{Station: "pcba", DeviceSN: "UMI0000000000001", Result: "PASS"})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if got, want := filepath.Base(path), "factory-log-20261214.csv"; got != want {
		t.Fatalf("ledger file = %s, want %s", got, want)
	}
	if got := filepath.Base(w.TodayFilePath()); got != "factory-log-20261214.csv" {
		t.Fatalf("TodayFilePath = %s", got)
	}
	sum := w.ReadTodaySummary(5)
	if sum.Date != "2026-12-14" || sum.PassCount != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if sum.Recent[0].TimestampUTC != "2026-12-13T23:30:00Z" {
		t.Fatalf("timestamp column must stay UTC, got %s", sum.Recent[0].TimestampUTC)
	}
}

func TestCheckWritableProbesExistingTodayCSVDirectly(t *testing.T) {
	dir := t.TempDir()
	fixedNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	w := &Writer{Dir: dir, Now: func() time.Time { return fixedNow }, Location: time.UTC}
	path, err := w.Append(Record{Station: "pcba", DeviceSN: "UMI0000000000001", Result: "PASS"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.CheckWritable(); err != nil {
		t.Fatalf("writable CSV should pass CheckWritable: %v", err)
	}
	// 模拟 Windows Excel 独占占用或只读锁表：置只读后 CheckWritable 必须在触板前直接拦截
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(path, 0o644) }()
	if os.Geteuid() != 0 {
		if err := w.CheckWritable(); err == nil {
			t.Fatal("locked/read-only today CSV must fail CheckWritable before touching board")
		}
	}
}
