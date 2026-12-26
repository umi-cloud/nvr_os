package proto

import "testing"

func TestStructuredAgingParsers(t *testing.T) {
	t.Run("ParseAgingProgressJSON", func(t *testing.T) {
		raw := `{"status":"running","elapsed_s":900,"target_s":7200,"temp_c":61,"max_temp_c":65,"limit_temp_c":85,"loads":[{"name":"ddr1","rounds":3,"status":"running"},{"name":"npu","rounds":120,"status":"pass"}]}`
		ag, ok := ParseAgingProgressJSON(raw)
		if !ok || ag.Status != "running" || ag.ElapsedS != 900 || ag.TargetS != 7200 || ag.TempC != 61 || ag.MaxTempC != 65 || len(ag.Loads) != 2 {
			t.Fatalf("unexpected progress parse: ok=%v ag=%+v", ok, ag)
		}
	})

	t.Run("ParsePersistedAgingJSON", func(t *testing.T) {
		raw := `{"status":"pass","elapsed_s":7200,"target_s":7200,"max_temp_c":68,"limit_temp_c":85,"finished_at":"2026-12-26T05:00:00Z","loads":[{"name":"ddr1","rounds":12,"status":"pass"},{"name":"npu","rounds":400,"status":"pass"}]}`
		ag, ok := ParsePersistedAgingJSON(raw)
		if !ok || ag.Status != "pass" || ag.ElapsedS != 7200 || ag.MaxTempC != 68 || len(ag.Loads) != 2 {
			t.Fatalf("unexpected persisted aging parse: ok=%v ag=%+v", ok, ag)
		}
	})

	t.Run("ParseAgingFailJSON structured doc", func(t *testing.T) {
		raw := `{"finished_at":"2026-12-26T18:00:00Z","elapsed_s":1935,"target_s":7200,"reason":"thermal 87C >= 85C","max_temp_c":87,"limit_temp_c":85,"loads":{"ddr1":{"rounds":4,"status":"pass"},"npu":{"rounds":88,"status":"fail","err":"stalled 180s"}}}`
		ag, doc, ok := ParseAgingFailJSON(raw)
		if !ok || ag.Status != "fail" || ag.ElapsedS != 1935 || ag.TargetS != 7200 || ag.MaxTempC != 87 || ag.FailReason != "thermal 87C >= 85C" {
			t.Fatalf("unexpected aging-fail.json parse: ok=%v ag=%+v", ok, ag)
		}
		if len(ag.Loads) != 2 || ag.Loads[0].Name != "ddr1" || ag.Loads[0].Status != "pass" || ag.Loads[1].Name != "npu" || ag.Loads[1].Status != "fail" || ag.Loads[1].Message != "stalled 180s" {
			t.Fatalf("unexpected loads from aging-fail.json: %+v", ag.Loads)
		}
		summary := FormatAgingFailSummary(doc)
		if summary == "" {
			t.Fatal("FormatAgingFailSummary returned empty string")
		}
	})

	t.Run("ParseAgingFailJSON rejects invalid JSON", func(t *testing.T) {
		if _, _, ok := ParseAgingFailJSON("not json"); ok {
			t.Fatal("expected invalid JSON to return ok=false")
		}
	})
}
