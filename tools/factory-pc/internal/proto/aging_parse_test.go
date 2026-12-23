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
}
