package proto

import "testing"

func TestAgingParsersTableDriven(t *testing.T) {
	t.Run("ParseAgingFailText", func(t *testing.T) {
		cases := []struct {
			name       string
			raw        string
			wantReason string
			wantEl     int
			wantTgt    int
			wantMax    int
			wantFin    string
		}{
			{
				name:       "standard thermal fail with timestamp",
				raw:        "thermal 85C >= 85C\nat 86:10 of 120:00, max 85C, 2026-12-22 20:09:05\n",
				wantReason: "thermal 85C >= 85C",
				wantEl:     86*60 + 10,
				wantTgt:    120 * 60,
				wantMax:    85,
				wantFin:    "2026-12-22 20:09:05",
			},
			{
				name:       "leading blank line without timestamp",
				raw:        "\nddr1 FAILURE in round 2\nat 18:05 of 120:00, max 72C\n",
				wantReason: "ddr1 FAILURE in round 2",
				wantEl:     18*60 + 5,
				wantTgt:    120 * 60,
				wantMax:    72,
			},
			{
				name:       "plain error without timing line",
				raw:        "USERDATA NOT MOUNTED",
				wantReason: "USERDATA NOT MOUNTED",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := ParseAgingFailText(tc.raw)
				if got.Status != "fail" || got.FailReason != tc.wantReason ||
					got.ElapsedS != tc.wantEl || got.TargetS != tc.wantTgt ||
					got.MaxTempC != tc.wantMax || got.FinishedAt != tc.wantFin {
					t.Fatalf("got %+v, want reason=%q el=%d tgt=%d max=%d fin=%q",
						got, tc.wantReason, tc.wantEl, tc.wantTgt, tc.wantMax, tc.wantFin)
				}
			})
		}
	})

	t.Run("ParseAgingScreenLoads", func(t *testing.T) {
		raw := "ddr1|RUN||4 rounds\n" +
			"ddr2|FAIL||load process exited unexpectedly (rounds=3) | oom\n" +
			"npu|OK||120 rounds\n" +
			"thermal|FAIL||now 85C, max 85C, limit 85C\n"
		loads := ParseAgingScreenLoads(raw)
		if len(loads) != 3 {
			t.Fatalf("expected 3 loads (skipping thermal), got %d: %+v", len(loads), loads)
		}
		if loads[0].Status != "running" || loads[0].Rounds != 4 {
			t.Fatalf("unexpected loads[0]: %+v", loads[0])
		}
		if loads[1].Status != "fail" || loads[1].Rounds != 3 || loads[1].Message != "load process exited unexpectedly (rounds=3) | oom" {
			t.Fatalf("unexpected loads[1]: %+v", loads[1])
		}
		if loads[2].Status != "pass" || loads[2].Rounds != 120 {
			t.Fatalf("unexpected loads[2]: %+v", loads[2])
		}
	})

	t.Run("ParsePersistedAgingJSON unified fail schema", func(t *testing.T) {
		raw := `{"aging":"FAIL","status":"fail","seconds":5170,"elapsed_s":5170,"target_s":7200,"temp_c":85,"max_temp":85,"max_temp_c":85,"limit_temp_c":85,"loads":[{"name":"ddr1","rounds":4,"status":"running"}],"reason":"thermal 85C >= 85C","fail_reason":"thermal 85C >= 85C","finished_at":"2026-12-23T06:00:00Z"}`
		ag, ok := ParsePersistedAgingJSON(raw)
		if !ok || ag.Status != "fail" || ag.ElapsedS != 5170 || ag.TargetS != 7200 || ag.MaxTempC != 85 || len(ag.Loads) != 1 {
			t.Fatalf("unexpected unified fail parse: ok=%v ag=%+v", ok, ag)
		}
	})

	t.Run("ParseAgingProgressJSON legacy ipc-os detail OK FAIL ts", func(t *testing.T) {
		raw := `{"status":"FAIL","elapsed_s":900,"target_s":7200,"temp_c":86,"max_temp_c":86,"limit_temp_c":85,"loads":[{"name":"ddr","status":"OK","detail":"rounds=3"},{"name":"npu","status":"FAIL","detail":"rounds=12"}],"fail_reason":"thermal 86C >= 85C","ts":"2026-12-26T18:00:00Z"}`
		ag, ok := ParseAgingProgressJSON(raw)
		if !ok || ag.Status != "fail" || ag.FinishedAt != "2026-12-26T18:00:00Z" || len(ag.Loads) != 2 {
			t.Fatalf("unexpected legacy progress parse: ok=%v ag=%+v", ok, ag)
		}
		if ag.Loads[0].Status != "pass" || ag.Loads[0].Rounds != 3 || ag.Loads[0].Message != "rounds=3" {
			t.Fatalf("unexpected loads[0]: %+v", ag.Loads[0])
		}
		if ag.Loads[1].Status != "fail" || ag.Loads[1].Rounds != 12 || ag.Loads[1].Message != "rounds=12" {
			t.Fatalf("unexpected loads[1]: %+v", ag.Loads[1])
		}
	})

	t.Run("ParsePersistedAgingJSON legacy ipc-os ts and uppercase PASS", func(t *testing.T) {
		raw := `{"status":"PASS","minutes":120,"max_temp_c":64,"ddr_rounds":8,"npu_rounds":200,"ts":"2026-12-26T18:00:00Z"}`
		ag, ok := ParsePersistedAgingJSON(raw)
		if !ok || ag.Status != "pass" || ag.ElapsedS != 7200 || ag.FinishedAt != "2026-12-26T18:00:00Z" || len(ag.Loads) != 2 {
			t.Fatalf("unexpected legacy ipc persisted parse: ok=%v ag=%+v", ok, ag)
		}
	})

	t.Run("ParseAgingFailText ipc-os format", func(t *testing.T) {
		raw := "AGING FAIL (2026-12-26T18:00:00Z): ddr aging stalled (2 rounds in 900s), max_temp=79C, ddr_rounds=2, npu_rounds=45\n"
		ag := ParseAgingFailText(raw)
		if ag.Status != "fail" || ag.FinishedAt != "2026-12-26T18:00:00Z" || ag.MaxTempC != 79 ||
			ag.FailReason != "ddr aging stalled (2 rounds in 900s)" || len(ag.Loads) != 2 {
			t.Fatalf("unexpected ipc fail text parse: %+v", ag)
		}
		if ag.Loads[0].Name != "ddr" || ag.Loads[0].Rounds != 2 || ag.Loads[0].Status != "fail" {
			t.Fatalf("unexpected ddr load: %+v", ag.Loads[0])
		}
		if ag.Loads[1].Name != "npu" || ag.Loads[1].Rounds != 45 || ag.Loads[1].Status != "pass" {
			t.Fatalf("unexpected npu load: %+v", ag.Loads[1])
		}
	})

	t.Run("ParseAgingFailText hybrid at-line plus ipc metrics", func(t *testing.T) {
		raw := "AGING FAIL (2026-12-26T18:10:00Z): thermal 87C >= 85C, max_temp=87C, ddr_rounds=4, npu_rounds=88\nat 32:15 of 120:00\n"
		ag := ParseAgingFailText(raw)
		if ag.Status != "fail" || ag.ElapsedS != 32*60+15 || ag.TargetS != 120*60 ||
			ag.MaxTempC != 87 || ag.FinishedAt != "2026-12-26T18:10:00Z" ||
			ag.FailReason != "thermal 87C >= 85C" || len(ag.Loads) != 2 {
			t.Fatalf("unexpected hybrid ipc fail parse: %+v", ag)
		}
	})
}
