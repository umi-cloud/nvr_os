package board

import "testing"

func TestProfileFromCapabilities(t *testing.T) {
	nvr := ProfileFromCapabilities("rv1126b-sata", "nvr-os", 2, "sznvrn")
	if nvr.Board != "rv1126b-sata" || nvr.OSFamily != "nvr-os" || nvr.MACCount != 2 || nvr.SNPrefix != "SZNVRN" {
		t.Fatalf("unexpected NVR profile: %+v", nvr)
	}
	ipc := ProfileFromCapabilities("rv1126b-ipc", "ipc-os", 1, "sznvrb")
	if ipc.Board != "rv1126b-ipc" || ipc.OSFamily != "ipc-os" || ipc.MACCount != 1 || ipc.SNPrefix != "SZNVRB" {
		t.Fatalf("unexpected IPC profile: %+v", ipc)
	}
}

func TestParseStageInfo(t *testing.T) {
	info := ParseStageInfo("stage: <empty>\nsn   : <empty>\nmac1 : <empty>\nmac2 : <empty>\n")
	if info.Stage != "" || info.SN != "" || info.MAC1 != "" || info.MAC2 != "" {
		t.Fatalf("empty stage parse failed: %+v", info)
	}
	info = ParseStageInfo("stage: aging-pass\nsn   : UMI0000000000001\nmac1 : 02:AA:BB:CC:DD:01\nmac2 : 02:AA:BB:CC:DD:02\n")
	if info.Stage != "aging-pass" || info.SN != "UMI0000000000001" || info.MAC1 != "02:aa:bb:cc:dd:01" || info.MAC2 != "02:aa:bb:cc:dd:02" {
		t.Fatalf("stage info parse failed: %+v", info)
	}
}

func TestParseResult(t *testing.T) {
	out := `{"item":"ddr","pass":true,"msg":"3951MB","sec":1}
{"item":"tee","pass":true,"msg":"ok","sec":1}
{"board":"rv1126b-sata","stage":"pcba","sn":"","result":"PASS","full":true,"failed":[],"time":"2026-12-26T00:00:00Z"}
`
	res := ParseResult(out)
	if !res.FullPass || len(res.Items) != 2 || res.Status != "PASS" {
		t.Fatalf("ParseResult unexpected: %+v", res)
	}

	skippedOut := `{"item":"ddr","pass":true,"skip":true,"msg":"skipped","sec":0}
{"board":"rv1126b-sata","stage":"","sn":"","result":"PASS","full":true}
`
	res = ParseResult(skippedOut)
	if res.FullPass || !res.SkippedAny {
		t.Fatalf("skipped item must not be FullPass: %+v", res)
	}
}

func TestParseBarcodeAndValidateIdentityStrict(t *testing.T) {
	sn, macs, err := ParseBarcode("SZNVRN0000000001 02AABBCCDD01 02-AA-BB-CC-DD-02")
	if err != nil {
		t.Fatalf("ParseBarcode combined failed: %v", err)
	}
	if sn != "SZNVRN0000000001" || len(macs) != 2 || macs[0] != "02:aa:bb:cc:dd:01" || macs[1] != "02:aa:bb:cc:dd:02" {
		t.Fatalf("unexpected parsed values: sn=%s macs=%v", sn, macs)
	}

	nvrProf := ProfileFromCapabilities("rv1126b-sata", "nvr-os", 2, "SZNVRN")
	ipcProf := ProfileFromCapabilities("rv1126b-ipc", "ipc-os", 1, "SZNVRB")

	if err := ValidateIdentity(nvrProf, sn, macs[0], macs[1]); err != nil {
		t.Fatalf("ValidateIdentity NVR failed: %v", err)
	}
	// 混板拦截 1：前缀不匹配
	if err := ValidateIdentity(ipcProf, sn, macs[0], ""); err == nil {
		t.Fatal("mismatched sn_prefix must fail")
	}
	// 混板拦截 2：单网口板型传 MAC2 必须拒绝
	if err := ValidateIdentity(ipcProf, "SZNVRB0000000001", macs[0], macs[1]); err == nil {
		t.Fatal("1-MAC profile with non-empty MAC2 must fail")
	}
	// 双网口板型重复 MAC1/MAC2 拒绝
	if err := ValidateIdentity(nvrProf, sn, macs[0], macs[0]); err == nil {
		t.Fatal("duplicate MAC1/MAC2 should fail")
	}
	if _, _, err := ParseBarcode("03:aa:bb:cc:dd:01"); err == nil {
		t.Fatal("multicast MAC should fail")
	}
	if err := ValidateIdentity(ipcProf, "SZNVRB0000000001", macs[0], ""); err != nil {
		t.Fatalf("ValidateIdentity IPC 1-MAC failed: %v", err)
	}
	// 全角字符与控制符归一化
	snFW, macsFW, err := ParseBarcode("ＵＭＩ００００００００００００２\u3000０２：ＡＡ：ＢＢ：ＣＣ：ＤＤ：０１\x07")
	if err != nil || snFW != "UMI0000000000002" || len(macsFW) != 1 || macsFW[0] != "02:aa:bb:cc:dd:01" {
		t.Fatalf("unexpected fullwidth parse: sn=%q macs=%v err=%v", snFW, macsFW, err)
	}
	// ValidateIdentity 拒绝小写 SN
	if err := ValidateIdentity(ProfileFromCapabilities("rv1126b-ipc", "ipc-os", 1, ""), "umi3026121800001", "02:aa:bb:cc:dd:03", ""); err == nil {
		t.Fatal("ValidateIdentity must reject lowercase SN")
	}
}
