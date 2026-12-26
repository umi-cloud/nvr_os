package board

import "testing"

func TestDetectProfile(t *testing.T) {
	nvr := DetectProfile("rv1126b-sata\n")
	if nvr.OSFamily != "nvr-os" || nvr.MACCount != 2 {
		t.Fatalf("unexpected NVR profile: %+v", nvr)
	}
	ipc := DetectProfile("rv1126b-ipc-v1\n")
	if ipc.OSFamily != "ipc-os" || ipc.MACCount != 1 {
		t.Fatalf("unexpected IPC profile: %+v", ipc)
	}
}

func TestParseStage(t *testing.T) {
	st, sn := ParseStage("<empty>\n")
	if st != "" || sn != "" {
		t.Fatalf("empty nvr stage failed: st=%q sn=%q", st, sn)
	}
	st, sn = ParseStage("pcba-pass\n")
	if st != "pcba-pass" || sn != "" {
		t.Fatalf("nvr stage failed: st=%q sn=%q", st, sn)
	}
	st, sn = ParseStage("stage: aging-pass\nsn   : UMI0000000000001\n")
	if st != "aging-pass" || sn != "UMI0000000000001" {
		t.Fatalf("ipc stage failed: st=%q sn=%q", st, sn)
	}
}

func TestParseResultDualOS(t *testing.T) {
	nvrOut := `{"item":"ddr","pass":true,"msg":"3880MB","sec":1}
{"item":"tee","pass":true,"msg":"ok","sec":1}
{"board":"rv1126b-nvr-sata","stage":"pcba","sn":"","result":"PASS","full":true,"failed":[],"time":"2026-12-13T00:00:00Z"}
`
	res := ParseResult(nvrOut)
	if !res.FullPass || len(res.Items) != 2 || res.Status != "PASS" {
		t.Fatalf("nvr ParseResult unexpected: %+v", res)
	}

	ipcOut := `{"item":"board","status":"PASS","seconds":1,"message":"umi-rv1126b-ipc"}
{"item":"ddr","status":"PASS","seconds":2,"message":"1986MB ok"}
{"item":"tf","status":"SKIP","seconds":0,"message":"skipped by FACTORY_SKIP"}
{"item":"eth","status":"FAIL","seconds":12,"message":"eth0 no link"}
{"board":"umi-rv1126b-ipc","overall":"FAIL","full_pass":false,"total":4,"passed":2,"failed":1,"skipped":1,"ts":"2026-12-26T08:00:00Z"}
`
	res = ParseResult(ipcOut)
	if res.Status != "FAIL" || res.FullPass || !res.SkippedAny || res.Time != "2026-12-26T08:00:00Z" || len(res.Items) != 4 {
		t.Fatalf("ipc ParseResult unexpected: %+v", res)
	}
	if !res.Items[0].Pass || res.Items[0].Sec != 1 || res.Items[0].Msg != "umi-rv1126b-ipc" {
		t.Fatalf("ipc pass item mismatch: %+v", res.Items[0])
	}
	if !res.Items[2].Skip || res.Items[2].Pass || res.Items[2].Msg != "skipped by FACTORY_SKIP" {
		t.Fatalf("ipc skip item mismatch: %+v", res.Items[2])
	}
	if res.Items[3].Pass || res.Items[3].Skip || res.Items[3].Sec != 12 || res.Items[3].Msg != "eth0 no link" {
		t.Fatalf("ipc fail item mismatch: %+v", res.Items[3])
	}

	ipcPassOut := `{"item":"tee","status":"PASS","seconds":1,"message":"ok"}
{"board":"rv1126b-ipc","stage":"pcba","sn":"IPC1234567890123","overall":"PASS","full_pass":true}
`
	res = ParseResult(ipcPassOut)
	if !res.FullPass || res.SN != "IPC1234567890123" || res.Status != "PASS" || len(res.Items) != 1 || !res.Items[0].Pass {
		t.Fatalf("ipc pass ParseResult unexpected: %+v", res)
	}

	skippedOut := `{"item":"ddr","pass":true,"skip":true,"msg":"skipped","sec":0}
{"board":"rv1126b-nvr-sata","stage":"","sn":"","result":"PASS","full":true}
`
	res = ParseResult(skippedOut)
	if res.FullPass {
		t.Fatalf("skipped item must not be FullPass: %+v", res)
	}
}

func TestParseBarcodeAndValidateIdentity(t *testing.T) {
	sn, macs, err := ParseBarcode("UMI0000000000001 02AABBCCDD01 02-AA-BB-CC-DD-02")
	if err != nil {
		t.Fatalf("ParseBarcode combined failed: %v", err)
	}
	if sn != "UMI0000000000001" || len(macs) != 2 || macs[0] != "02:aa:bb:cc:dd:01" || macs[1] != "02:aa:bb:cc:dd:02" {
		t.Fatalf("unexpected parsed values: sn=%s macs=%v", sn, macs)
	}
	if err := ValidateIdentity(DetectProfile("rv1126b-sata"), sn, macs[0], macs[1]); err != nil {
		t.Fatalf("ValidateIdentity NVR failed: %v", err)
	}
	if err := ValidateIdentity(DetectProfile("rv1126b-sata"), sn, macs[0], macs[0]); err == nil {
		t.Fatal("duplicate MAC1/MAC2 should fail")
	}
	if _, _, err := ParseBarcode("03:aa:bb:cc:dd:01"); err == nil {
		t.Fatal("multicast MAC should fail")
	}
	if err := ValidateIdentity(DetectProfile("rv1126b-ipc"), sn, macs[0], ""); err != nil {
		t.Fatalf("ValidateIdentity IPC 1-MAC failed: %v", err)
	}
	// 全角字符与控制符归一化（防 Windows 中文输入法干扰扫码枪）
	snFW, macsFW, err := ParseBarcode("ＵＭＩ００００００００００００２\u3000０２：ＡＡ：ＢＢ：ＣＣ：ＤＤ：０１\x07")
	if err != nil {
		t.Fatalf("ParseBarcode fullwidth failed: %v", err)
	}
	if snFW != "UMI0000000000002" || len(macsFW) != 1 || macsFW[0] != "02:aa:bb:cc:dd:01" {
		t.Fatalf("unexpected fullwidth parse: sn=%q macs=%v", snFW, macsFW)
	}
	// 小写及全角小写 SN 统一转为全大写（防 Caps Lock 翻转大小写）
	snLow, macsLow, err := ParseBarcode("umi3026121800001 02:aa:bb:cc:dd:03")
	if err != nil {
		t.Fatalf("ParseBarcode lowercase SN failed: %v", err)
	}
	if snLow != "UMI3026121800001" || len(macsLow) != 1 || macsLow[0] != "02:aa:bb:cc:dd:03" {
		t.Fatalf("unexpected lowercase SN parse: sn=%q macs=%v", snLow, macsLow)
	}
	snFWLow, _, err := ParseBarcode("ｕｍｉ３０２６１２１８００００１")
	if err != nil || snFWLow != "UMI3026121800001" {
		t.Fatalf("fullwidth lowercase SN failed: sn=%q err=%v", snFWLow, err)
	}
	// ValidateIdentity 严格拒绝未归一的小写 SN
	if err := ValidateIdentity(DetectProfile("rv1126b-ipc"), "umi3026121800001", "02:aa:bb:cc:dd:03", ""); err == nil {
		t.Fatal("ValidateIdentity must reject lowercase SN")
	}
}
