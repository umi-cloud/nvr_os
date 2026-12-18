package ledger

import (
	"fmt"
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
	sum1, passed1 := w.ReadTodaySummary(10)
	if sum1.PassCount != 1 || sum1.FailCount != 0 || !passed1["UMI0000000000001"] {
		t.Fatalf("unexpected sum1: %+v passed=%v", sum1, passed1)
	}
	passed1["MUTATED"] = true
	sum1.Recent[0].DeviceSN = "MUTATED"

	sum2, passed2 := w.ReadTodaySummary(10)
	if passed2["MUTATED"] || sum2.Recent[0].DeviceSN != "UMI0000000000001" {
		t.Fatalf("cache copy isolation broken: sum2=%+v passed2=%v", sum2, passed2)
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
			_, _ = w.ReadTodaySummary(15)
			_, _, _ = w.ReadTodayFile()
		}()
	}
	wg.Wait()

	sumFinal, passedFinal := w.ReadTodaySummary(15)
	if sumFinal.PassCount != 7 || len(passedFinal) != 7 {
		t.Fatalf("expected 7 passed records after concurrent writes, got pass=%d map=%d", sumFinal.PassCount, len(passedFinal))
	}
}
