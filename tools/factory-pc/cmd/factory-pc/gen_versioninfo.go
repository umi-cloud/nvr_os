//go:build ignore

// gen_versioninfo.go 生成可复现的 Windows amd64 COFF 资源文件 resource_windows_amd64.syso，
// 同时封装：
//   - RT_ICON (3)       : 来自 ../../internal/web/static/favicon.ico 的全部图标帧
//   - RT_GROUP_ICON (14): 应用主图标组（ID=1）
//   - RT_VERSION (16)   : 严格遵循 DWORD_ALIGN 的 VS_VERSION_INFO / StringFileInfo / VarFileInfo
//
// 无需外部 windres 或第三方工具。用法：go generate ./cmd/factory-pc
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

const (
	langNeutral = 0x0000
	langZhCN    = 0x0804 // zh-CN
	charsetID   = 0x04B0 // Unicode (1200)

	rtIcon      = 3
	rtGroupIcon = 14
	rtVersion   = 16
)

func readVersionNumbers() (uint16, uint16, uint16, uint16) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "VERSION"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "read VERSION: %v\n", err)
		os.Exit(1)
	}
	v := strings.TrimPrefix(strings.TrimSpace(string(raw)), "v")
	if idx := strings.IndexByte(v, '-'); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	var nums [4]uint16
	for i := 0; i < len(parts) && i < 4; i++ {
		n, err := strconv.Atoi(strings.TrimSpace(parts[i]))
		if err != nil || n < 0 || n > 65535 {
			fmt.Fprintf(os.Stderr, "invalid VERSION %q\n", string(raw))
			os.Exit(1)
		}
		nums[i] = uint16(n)
	}
	return nums[0], nums[1], nums[2], nums[3]
}

type rsrcLeaf struct {
	typeID  uint32
	nameID  uint32
	langID  uint32
	payload []byte
}

func main() {
	icoPath := filepath.Join("..", "..", "internal", "web", "static", "favicon.ico")
	icoBytes, err := os.ReadFile(icoPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read %s: %v\n", icoPath, err)
		os.Exit(1)
	}
	iconLeaves, groupPayload, err := parseICOToResources(icoBytes)
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse %s: %v\n", icoPath, err)
		os.Exit(1)
	}

	var leaves []rsrcLeaf
	leaves = append(leaves, iconLeaves...)
	leaves = append(leaves, rsrcLeaf{
		typeID:  rtGroupIcon,
		nameID:  1,
		langID:  langNeutral,
		payload: groupPayload,
	})
	leaves = append(leaves, rsrcLeaf{
		typeID:  rtVersion,
		nameID:  1,
		langID:  langZhCN,
		payload: buildVSVersionInfo(),
	})

	coff := buildCOFFResourcesAMD64(leaves)
	outPath := "resource_windows_amd64.syso"
	if err := os.WriteFile(outPath, coff, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", outPath, err)
		os.Exit(1)
	}
	fmt.Printf("generated %s (%d bytes, %d icons + group + version)\n", outPath, len(coff), len(iconLeaves))
}

// parseICOToResources 解析标准 ICO 文件为 RT_ICON 叶子列表与 RT_GROUP_ICON 载荷。
func parseICOToResources(ico []byte) ([]rsrcLeaf, []byte, error) {
	if len(ico) < 6 {
		return nil, nil, fmt.Errorf("ico too small: %d", len(ico))
	}
	reserved := binary.LittleEndian.Uint16(ico[0:2])
	typ := binary.LittleEndian.Uint16(ico[2:4])
	count := int(binary.LittleEndian.Uint16(ico[4:6]))
	if reserved != 0 || typ != 1 || count <= 0 {
		return nil, nil, fmt.Errorf("invalid ico header: reserved=%d type=%d count=%d", reserved, typ, count)
	}
	if len(ico) < 6+count*16 {
		return nil, nil, fmt.Errorf("ico directory truncated: len=%d count=%d", len(ico), count)
	}

	var grp bytes.Buffer
	grp.Write(ico[0:6]) // GRPICONDIR header 与 ICONDIR 相同

	leaves := make([]rsrcLeaf, 0, count)
	for i := 0; i < count; i++ {
		ent := ico[6+i*16 : 6+(i+1)*16]
		size := binary.LittleEndian.Uint32(ent[8:12])
		offset := binary.LittleEndian.Uint32(ent[12:16])
		if uint64(offset)+uint64(size) > uint64(len(ico)) || size == 0 {
			return nil, nil, fmt.Errorf("ico entry %d OOB: offset=%d size=%d len=%d", i+1, offset, size, len(ico))
		}
		iconID := uint16(i + 1)
		// GRPICONDIRENTRY (14B) = 前 12B 属性 + 2B nID
		grp.Write(ent[0:12])
		_ = binary.Write(&grp, binary.LittleEndian, iconID)

		img := make([]byte, size)
		copy(img, ico[offset:offset+size])
		leaves = append(leaves, rsrcLeaf{
			typeID:  rtIcon,
			nameID:  uint32(iconID),
			langID:  langNeutral,
			payload: img,
		})
	}
	return leaves, grp.Bytes(), nil
}

func utf16Null(s string) []byte {
	u := utf16.Encode([]rune(s))
	u = append(u, 0)
	buf := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(buf[i*2:], v)
	}
	return buf
}

func align4(b *bytes.Buffer) {
	for b.Len()%4 != 0 {
		b.WriteByte(0)
	}
}

// buildBlock 构造标准 Windows 版本信息块（头部 6 字节 + UTF-16LE key + DWORD 对齐 + 可选 value + 可选对齐子块）。
func buildBlock(wValueLen, wType uint16, key string, val []byte, children [][]byte) []byte {
	var b bytes.Buffer
	b.Write([]byte{0, 0}) // wLength 占位
	_ = binary.Write(&b, binary.LittleEndian, wValueLen)
	_ = binary.Write(&b, binary.LittleEndian, wType)
	b.Write(utf16Null(key))
	if len(val) > 0 || len(children) > 0 {
		align4(&b)
	}
	if len(val) > 0 {
		b.Write(val)
	}
	if len(children) > 0 {
		align4(&b)
		for i, ch := range children {
			if i > 0 {
				align4(&b)
			}
			b.Write(ch)
		}
	}
	out := b.Bytes()
	binary.LittleEndian.PutUint16(out[0:2], uint16(len(out)))
	return out
}

func buildStringEntry(k, v string) []byte {
	valBytes := utf16Null(v)
	wordLen := uint16(len(valBytes) / 2) // String 块的 wValueLength 单位是 UTF-16 WORD 数（含终止符）
	return buildBlock(wordLen, 1, k, valBytes, nil)
}

func buildVSVersionInfo() []byte {
	verMajor, verMinor, verPatch, verBuild := readVersionNumbers()
	// VS_FIXEDFILEINFO (52 bytes)
	var ffi bytes.Buffer
	_ = binary.Write(&ffi, binary.LittleEndian, uint32(0xFEEF04BD))                      // dwSignature
	_ = binary.Write(&ffi, binary.LittleEndian, uint32(0x00010000))                      // dwStrucVersion
	_ = binary.Write(&ffi, binary.LittleEndian, (uint32(verMajor)<<16)|uint32(verMinor)) // dwFileVersionMS
	_ = binary.Write(&ffi, binary.LittleEndian, (uint32(verPatch)<<16)|uint32(verBuild)) // dwFileVersionLS
	_ = binary.Write(&ffi, binary.LittleEndian, (uint32(verMajor)<<16)|uint32(verMinor)) // dwProductVersionMS
	_ = binary.Write(&ffi, binary.LittleEndian, (uint32(verPatch)<<16)|uint32(verBuild)) // dwProductVersionLS
	_ = binary.Write(&ffi, binary.LittleEndian, uint32(0x3F))                            // dwFileFlagsMask
	_ = binary.Write(&ffi, binary.LittleEndian, uint32(0))                               // dwFileFlags
	_ = binary.Write(&ffi, binary.LittleEndian, uint32(0x00040004))                      // dwFileOS (VOS_NT_WINDOWS32)
	_ = binary.Write(&ffi, binary.LittleEndian, uint32(0x00000001))                      // dwFileType (VFT_APP)
	_ = binary.Write(&ffi, binary.LittleEndian, uint32(0))                               // dwFileSubtype
	_ = binary.Write(&ffi, binary.LittleEndian, uint32(0))                               // dwFileDateMS
	_ = binary.Write(&ffi, binary.LittleEndian, uint32(0))                               // dwFileDateLS

	verStr := fmt.Sprintf("%d.%d.%d.%d", verMajor, verMinor, verPatch, verBuild)
	strEntries := [][]byte{
		buildStringEntry("CompanyName", "UMI"),
		buildStringEntry("FileDescription", "UMI 产线工具"),
		buildStringEntry("FileVersion", verStr),
		buildStringEntry("InternalName", "factory-pc"),
		buildStringEntry("OriginalFilename", "factory-pc.exe"),
		buildStringEntry("ProductName", "UMI 产线工具"),
		buildStringEntry("ProductVersion", verStr),
	}
	langHex := fmt.Sprintf("%04x%04x", langZhCN, charsetID)
	stringTable := buildBlock(0, 1, langHex, nil, strEntries)
	stringFileInfo := buildBlock(0, 1, "StringFileInfo", nil, [][]byte{stringTable})

	var transVal [4]byte
	binary.LittleEndian.PutUint16(transVal[0:2], langZhCN)
	binary.LittleEndian.PutUint16(transVal[2:4], charsetID)
	varEntry := buildBlock(4, 0, "Translation", transVal[:], nil)
	varFileInfo := buildBlock(0, 1, "VarFileInfo", nil, [][]byte{varEntry})

	return buildBlock(uint16(ffi.Len()), 0, "VS_VERSION_INFO", ffi.Bytes(), [][]byte{
		stringFileInfo,
		varFileInfo,
	})
}

// buildCOFFResourcesAMD64 按类型/名称/语言升序构建 3 层 .rsrc 资源目录与 AMD64 COFF 目标文件。
func buildCOFFResourcesAMD64(leaves []rsrcLeaf) []byte {
	sorted := append([]rsrcLeaf(nil), leaves...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].typeID != sorted[j].typeID {
			return sorted[i].typeID < sorted[j].typeID
		}
		if sorted[i].nameID != sorted[j].nameID {
			return sorted[i].nameID < sorted[j].nameID
		}
		return sorted[i].langID < sorted[j].langID
	})

	type nameGroup struct {
		nameID uint32
		leaves []rsrcLeaf
	}
	type typeGroup struct {
		typeID uint32
		names  []nameGroup
	}

	var types []typeGroup
	for _, lf := range sorted {
		if len(types) == 0 || types[len(types)-1].typeID != lf.typeID {
			types = append(types, typeGroup{typeID: lf.typeID})
		}
		tg := &types[len(types)-1]
		if len(tg.names) == 0 || tg.names[len(tg.names)-1].nameID != lf.nameID {
			tg.names = append(tg.names, nameGroup{nameID: lf.nameID})
		}
		ng := &tg.names[len(tg.names)-1]
		ng.leaves = append(ng.leaves, lf)
	}

	// 计算各层偏移：L1(Type) -> L2(Name...) -> L3(Lang...) -> DataEntries -> Payloads(4B 对齐)
	l1Size := 16 + len(types)*8
	l2Offsets := make([]uint32, len(types))
	cur := uint32(l1Size)
	for i, tg := range types {
		l2Offsets[i] = cur
		cur += uint32(16 + len(tg.names)*8)
	}

	var l3Offsets []uint32
	for _, tg := range types {
		for _, ng := range tg.names {
			l3Offsets = append(l3Offsets, cur)
			cur += uint32(16 + len(ng.leaves)*8)
		}
	}

	dataEntryStart := cur
	dataEntryOffsets := make([]uint32, len(sorted))
	for i := range sorted {
		dataEntryOffsets[i] = cur
		cur += 16
	}
	if cur%4 != 0 {
		cur += 4 - (cur % 4)
	}
	payloadOffsets := make([]uint32, len(sorted))
	for i, lf := range sorted {
		payloadOffsets[i] = cur
		cur += uint32(len(lf.payload))
		if cur%4 != 0 {
			cur += 4 - (cur % 4)
		}
	}

	var rsrc bytes.Buffer
	writeDirHeader := func(idCount int) {
		var hdr [16]byte
		binary.LittleEndian.PutUint16(hdr[14:16], uint16(idCount))
		rsrc.Write(hdr[:])
	}
	writeDirEntry := func(id, offset uint32, isSubdir bool) {
		var ent [8]byte
		binary.LittleEndian.PutUint32(ent[0:4], id)
		if isSubdir {
			offset |= 0x80000000
		}
		binary.LittleEndian.PutUint32(ent[4:8], offset)
		rsrc.Write(ent[:])
	}

	// Level 1: Types
	writeDirHeader(len(types))
	for i, tg := range types {
		writeDirEntry(tg.typeID, l2Offsets[i], true)
	}

	// Level 2: Names
	l3Idx := 0
	for _, tg := range types {
		writeDirHeader(len(tg.names))
		for _, ng := range tg.names {
			writeDirEntry(ng.nameID, l3Offsets[l3Idx], true)
			l3Idx++
		}
	}

	// Level 3: Languages
	leafIdx := 0
	for _, tg := range types {
		for _, ng := range tg.names {
			writeDirHeader(len(ng.leaves))
			for _, lf := range ng.leaves {
				writeDirEntry(lf.langID, dataEntryOffsets[leafIdx], false)
				leafIdx++
			}
		}
	}

	// IMAGE_RESOURCE_DATA_ENTRY 表
	if uint32(rsrc.Len()) != dataEntryStart {
		panic(fmt.Sprintf("rsrc layout mismatch: got %d, want %d", rsrc.Len(), dataEntryStart))
	}
	for i, lf := range sorted {
		var de [16]byte
		binary.LittleEndian.PutUint32(de[0:4], payloadOffsets[i])
		binary.LittleEndian.PutUint32(de[4:8], uint32(len(lf.payload)))
		rsrc.Write(de[:])
	}
	align4(&rsrc)

	// Payloads (4B aligned)
	for i, lf := range sorted {
		if uint32(rsrc.Len()) != payloadOffsets[i] {
			panic(fmt.Sprintf("payload %d offset mismatch: got %d, want %d", i, rsrc.Len(), payloadOffsets[i]))
		}
		rsrc.Write(lf.payload)
		align4(&rsrc)
	}
	rsrcBytes := rsrc.Bytes()

	// COFF 布局：20B FileHeader + 40B SectionHeader + len(rsrcBytes) + N*10B Relocs + 18B Symbol + 4B StringTable
	const (
		fileHdrSize = 20
		secHdrSize  = 40
		rawDataOff  = fileHdrSize + secHdrSize // 60
	)
	relocCount := len(sorted)
	relocOff := uint32(rawDataOff + len(rsrcBytes))
	symTableOff := relocOff + uint32(relocCount*10)

	var out bytes.Buffer
	// IMAGE_FILE_HEADER (20B): AMD64, Characteristics=0x0000（不置 32BIT_MACHINE）
	_ = binary.Write(&out, binary.LittleEndian, uint16(0x8664)) // IMAGE_FILE_MACHINE_AMD64
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))      // NumberOfSections
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))      // TimeDateStamp (deterministic)
	_ = binary.Write(&out, binary.LittleEndian, symTableOff)    // PointerToSymbolTable
	_ = binary.Write(&out, binary.LittleEndian, uint32(1))      // NumberOfSymbols
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))      // SizeOfOptionalHeader
	_ = binary.Write(&out, binary.LittleEndian, uint16(0x0000)) // Characteristics

	// IMAGE_SECTION_HEADER (40B) for ".rsrc"
	var name [8]byte
	copy(name[:], ".rsrc")
	out.Write(name[:])
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))              // VirtualSize
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))              // VirtualAddress
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(rsrcBytes))) // SizeOfRawData
	_ = binary.Write(&out, binary.LittleEndian, uint32(rawDataOff))     // PointerToRawData
	_ = binary.Write(&out, binary.LittleEndian, relocOff)               // PointerToRelocations
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))              // PointerToLinenumbers
	_ = binary.Write(&out, binary.LittleEndian, uint16(relocCount))     // NumberOfRelocations
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))              // NumberOfLinenumbers
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x40000040))     // CNT_INITIALIZED_DATA | MEM_READ

	out.Write(rsrcBytes)

	// IMAGE_RELOCATION (10B each): IMAGE_REL_AMD64_ADDR32NB (3) at each dataEntryOff -> symbol 0 (.rsrc)
	for _, deOff := range dataEntryOffsets {
		_ = binary.Write(&out, binary.LittleEndian, deOff)
		_ = binary.Write(&out, binary.LittleEndian, uint32(0))
		_ = binary.Write(&out, binary.LittleEndian, uint16(3))
	}

	// IMAGE_SYMBOL (18B): ".rsrc" section symbol
	out.Write(name[:])
	_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // Value
	_ = binary.Write(&out, binary.LittleEndian, int16(1))  // SectionNumber (1-based)
	_ = binary.Write(&out, binary.LittleEndian, uint16(0)) // Type
	out.WriteByte(3)                                       // StorageClass = IMAGE_SYM_CLASS_STATIC
	out.WriteByte(0)                                       // NumberOfAuxSymbols

	// Empty COFF String Table (4B length = 4)
	_ = binary.Write(&out, binary.LittleEndian, uint32(4))

	return out.Bytes()
}
