package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

type parsedRsrcEntry struct {
	typeID       uint32
	nameID       uint32
	langID       uint32
	dataEntryOff uint32
	payload      []byte
}

// TestWindowsVersionResourceSYSO 完整遍历 resource_windows_amd64.syso 的 COFF .rsrc 目录树与重定位表，
// 同时验证 5 张 RT_ICON（与 favicon.ico 逐字节一致）、RT_GROUP_ICON 及 DWORD_ALIGN 的 RT_VERSION。
func TestWindowsVersionResourceSYSO(t *testing.T) {
	raw, relocs, err := readCOFFRsrcAndRelocs("resource_windows_amd64.syso")
	if err != nil {
		t.Fatalf("read .rsrc section: %v", err)
	}

	entries, typeOrder := walkRsrcTree(t, raw)
	if len(typeOrder) != 3 || typeOrder[0] != 3 || typeOrder[1] != 14 || typeOrder[2] != 16 {
		t.Fatalf("expected ascending resource types [3 14 16], got %v", typeOrder)
	}
	if len(relocs) != len(entries) {
		t.Fatalf("relocation count = %d, want %d", len(relocs), len(entries))
	}
	relocSet := make(map[uint32]bool, len(relocs))
	for _, r := range relocs {
		relocSet[r] = true
	}

	icons := make(map[uint32][]byte)
	var groupIcon, versionPayload []byte
	for _, e := range entries {
		if !relocSet[e.dataEntryOff] {
			t.Errorf("missing ADDR32NB reloc for resource type=%d id=%d at 0x%x", e.typeID, e.nameID, e.dataEntryOff)
		}
		switch e.typeID {
		case 3:
			icons[e.nameID] = e.payload
		case 14:
			if e.nameID == 1 {
				groupIcon = e.payload
			}
		case 16:
			if e.nameID == 1 {
				versionPayload = e.payload
			}
		}
	}

	// 1. 校验 5 张 RT_ICON 与 favicon.ico 逐字节一致
	icoBytes, err := os.ReadFile(filepath.Join("..", "..", "internal", "web", "static", "favicon.ico"))
	if err != nil {
		t.Fatalf("read favicon.ico: %v", err)
	}
	icoCount := int(binary.LittleEndian.Uint16(icoBytes[4:6]))
	if len(icons) != icoCount {
		t.Fatalf("RT_ICON count = %d, want %d", len(icons), icoCount)
	}
	for i := 0; i < icoCount; i++ {
		ent := icoBytes[6+i*16 : 6+(i+1)*16]
		sz := binary.LittleEndian.Uint32(ent[8:12])
		off := binary.LittleEndian.Uint32(ent[12:16])
		want := icoBytes[off : off+sz]
		got := icons[uint32(i+1)]
		if !bytes.Equal(got, want) {
			t.Errorf("RT_ICON #%d payload mismatch (got %dB, want %dB)", i+1, len(got), len(want))
		}
	}

	// 2. 校验 RT_GROUP_ICON
	if len(groupIcon) != 6+icoCount*14 {
		t.Fatalf("RT_GROUP_ICON size = %d, want %d", len(groupIcon), 6+icoCount*14)
	}
	if int(binary.LittleEndian.Uint16(groupIcon[4:6])) != icoCount {
		t.Fatalf("RT_GROUP_ICON idCount mismatch")
	}
	for i := 0; i < icoCount; i++ {
		ent := groupIcon[6+i*14 : 6+(i+1)*14]
		if nID := binary.LittleEndian.Uint16(ent[12:14]); int(nID) != i+1 {
			t.Errorf("GRPICONDIRENTRY[%d].nID = %d, want %d", i, nID, i+1)
		}
	}

	// 3. 校验 RT_VERSION (VS_VERSION_INFO DWORD_ALIGN)
	if len(versionPayload) == 0 {
		t.Fatal("missing RT_VERSION payload")
	}
	verRaw, err := os.ReadFile(filepath.Join("..", "..", "VERSION"))
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	wantVer := strings.TrimPrefix(strings.TrimSpace(string(verRaw)), "v")
	if strings.Count(wantVer, ".") == 2 {
		wantVer += ".0"
	}

	gotStrings, gotTrans := walkVSVersionInfo(t, versionPayload)
	wantStrings := map[string]string{
		"CompanyName":      "UMI",
		"FileDescription":  "UMI 产线工具",
		"FileVersion":      wantVer,
		"InternalName":     "factory-pc",
		"OriginalFilename": "factory-pc.exe",
		"ProductName":      "UMI 产线工具",
		"ProductVersion":   wantVer,
	}
	for k, want := range wantStrings {
		if gotStrings[k] != want {
			t.Errorf("StringFileInfo[%q] = %q, want %q", k, gotStrings[k], want)
		}
	}
	if gotTrans != 0x04B00804 {
		t.Errorf("VarFileInfo Translation = 0x%08x, want 0x04b00804", gotTrans)
	}
}

func readCOFFRsrcAndRelocs(path string) ([]byte, []uint32, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	if len(data) < 60 {
		return nil, nil, fmt.Errorf("coff too small: %d", len(data))
	}
	machine := binary.LittleEndian.Uint16(data[0:2])
	if machine != 0x8664 {
		return nil, nil, fmt.Errorf("unexpected COFF machine 0x%x, want 0x8664", machine)
	}
	characteristics := binary.LittleEndian.Uint16(data[18:20])
	if characteristics&0x0100 != 0 {
		return nil, nil, fmt.Errorf("AMD64 COFF must not set IMAGE_FILE_32BIT_MACHINE (0x%04x)", characteristics)
	}
	secCount := binary.LittleEndian.Uint16(data[2:4])
	optSize := binary.LittleEndian.Uint16(data[16:18])
	off := 20 + int(optSize)
	for i := 0; i < int(secCount); i++ {
		hdr := data[off : off+40]
		if string(hdr[0:5]) == ".rsrc" {
			sz := binary.LittleEndian.Uint32(hdr[16:20])
			ptr := binary.LittleEndian.Uint32(hdr[20:24])
			relPtr := binary.LittleEndian.Uint32(hdr[24:28])
			relCnt := int(binary.LittleEndian.Uint16(hdr[32:34]))
			var relocs []uint32
			for r := 0; r < relCnt; r++ {
				ro := int(relPtr) + r*10
				vaddr := binary.LittleEndian.Uint32(data[ro : ro+4])
				rType := binary.LittleEndian.Uint16(data[ro+8 : ro+10])
				if rType != 3 {
					return nil, nil, fmt.Errorf("reloc %d type=%d, want ADDR32NB(3)", r, rType)
				}
				relocs = append(relocs, vaddr)
			}
			return data[ptr : ptr+sz], relocs, nil
		}
		off += 40
	}
	return nil, nil, fmt.Errorf(".rsrc section not found in %s", path)
}

func walkRsrcTree(t *testing.T, rsrc []byte) ([]parsedRsrcEntry, []uint32) {
	t.Helper()
	readDir := func(off uint32) [][2]uint32 {
		if int(off)+16 > len(rsrc) {
			t.Fatalf("dir OOB at 0x%x", off)
		}
		named := int(binary.LittleEndian.Uint16(rsrc[off+12 : off+14]))
		idCnt := int(binary.LittleEndian.Uint16(rsrc[off+14 : off+16]))
		total := named + idCnt
		out := make([][2]uint32, 0, total)
		for i := 0; i < total; i++ {
			eo := int(off) + 16 + i*8
			out = append(out, [2]uint32{
				binary.LittleEndian.Uint32(rsrc[eo : eo+4]),
				binary.LittleEndian.Uint32(rsrc[eo+4 : eo+8]),
			})
		}
		return out
	}

	var out []parsedRsrcEntry
	var typeOrder []uint32
	for _, te := range readDir(0) {
		typeID := te[0]
		typeOrder = append(typeOrder, typeID)
		if te[1]&0x80000000 == 0 {
			t.Fatalf("type %d does not point to subdir", typeID)
		}
		for _, ne := range readDir(te[1] & 0x7fffffff) {
			nameID := ne[0]
			if ne[1]&0x80000000 == 0 {
				t.Fatalf("name %d/%d does not point to subdir", typeID, nameID)
			}
			for _, le := range readDir(ne[1] & 0x7fffffff) {
				langID := le[0]
				if le[1]&0x80000000 != 0 {
					t.Fatalf("lang %d/%d/%d points to subdir", typeID, nameID, langID)
				}
				deOff := le[1]
				if int(deOff)+16 > len(rsrc) {
					t.Fatalf("data entry OOB at 0x%x", deOff)
				}
				pOff := binary.LittleEndian.Uint32(rsrc[deOff : deOff+4])
				pSz := binary.LittleEndian.Uint32(rsrc[deOff+4 : deOff+8])
				if int(pOff+pSz) > len(rsrc) {
					t.Fatalf("payload OOB: off=0x%x sz=%d total=%d", pOff, pSz, len(rsrc))
				}
				out = append(out, parsedRsrcEntry{
					typeID:       typeID,
					nameID:       nameID,
					langID:       langID,
					dataEntryOff: deOff,
					payload:      rsrc[pOff : pOff+pSz],
				})
			}
		}
	}
	return out, typeOrder
}

func align4Int(n int) int { return (n + 3) &^ 3 }

func parseVersionBlockHeader(t *testing.T, buf []byte, off int) (wLen, wValLen, wType uint16, key string, nextOff int) {
	t.Helper()
	if off+6 > len(buf) {
		t.Fatalf("block header OOB at 0x%x (len=0x%x)", off, len(buf))
	}
	wLen = binary.LittleEndian.Uint16(buf[off : off+2])
	wValLen = binary.LittleEndian.Uint16(buf[off+2 : off+4])
	wType = binary.LittleEndian.Uint16(buf[off+4 : off+6])
	if wLen < 6 || off+int(wLen) > len(buf) {
		t.Fatalf("invalid wLength=%d at 0x%x (len=0x%x)", wLen, off, len(buf))
	}
	p := off + 6
	var u16 []uint16
	for p+2 <= off+int(wLen) {
		ch := binary.LittleEndian.Uint16(buf[p : p+2])
		p += 2
		if ch == 0 {
			break
		}
		u16 = append(u16, ch)
	}
	key = string(utf16.Decode(u16))
	return wLen, wValLen, wType, key, align4Int(p)
}

func walkVSVersionInfo(t *testing.T, buf []byte) (map[string]string, uint32) {
	t.Helper()
	rootLen, rootValLen, _, rootKey, pos := parseVersionBlockHeader(t, buf, 0)
	if rootKey != "VS_VERSION_INFO" {
		t.Fatalf("root key = %q, want VS_VERSION_INFO", rootKey)
	}
	if rootValLen != 52 {
		t.Fatalf("VS_FIXEDFILEINFO len = %d, want 52", rootValLen)
	}
	sig := binary.LittleEndian.Uint32(buf[pos : pos+4])
	if sig != 0xFEEF04BD {
		t.Fatalf("VS_FIXEDFILEINFO signature = 0x%08x, want 0xfeef04bd", sig)
	}
	pos = align4Int(pos + int(rootValLen))

	stringsMap := make(map[string]string)
	var trans uint32

	for pos < int(rootLen) {
		chLen, _, _, chKey, chPos := parseVersionBlockHeader(t, buf, pos)
		chEnd := pos + int(chLen)
		switch chKey {
		case "StringFileInfo":
			for chPos < chEnd {
				stLen, _, _, _, stPos := parseVersionBlockHeader(t, buf, chPos)
				stEnd := chPos + int(stLen)
				for stPos < stEnd {
					eLen, eValWords, eType, eKey, valPos := parseVersionBlockHeader(t, buf, stPos)
					if eType != 1 {
						t.Fatalf("String %q wType=%d, want 1", eKey, eType)
					}
					valByteLen := int(eValWords) * 2
					if valPos+valByteLen > stPos+int(eLen) {
						t.Fatalf("String %q value OOB: valPos=0x%x bytes=%d end=0x%x", eKey, valPos, valByteLen, stPos+int(eLen))
					}
					var u16 []uint16
					for i := 0; i < int(eValWords); i++ {
						c := binary.LittleEndian.Uint16(buf[valPos+i*2 : valPos+i*2+2])
						if c == 0 {
							break
						}
						u16 = append(u16, c)
					}
					stringsMap[eKey] = string(utf16.Decode(u16))
					stPos = align4Int(stPos + int(eLen))
				}
				chPos = align4Int(chPos + int(stLen))
			}
		case "VarFileInfo":
			for chPos < chEnd {
				vLen, vValBytes, _, vKey, valPos := parseVersionBlockHeader(t, buf, chPos)
				if vKey == "Translation" && vValBytes >= 4 {
					trans = binary.LittleEndian.Uint32(buf[valPos : valPos+4])
				}
				chPos = align4Int(chPos + int(vLen))
			}
		default:
			t.Fatalf("unexpected VS_VERSION_INFO child block %q at 0x%x", chKey, pos)
		}
		pos = align4Int(pos + int(chLen))
	}
	return stringsMap, trans
}
