//go:build windows && amd64

package dhcpserver

import (
	"testing"
	"unsafe"
)

// TestWindowsAMD64StructLayouts 强校验 Windows amd64 平台 Win32/Winsock 结构体尺寸与字段偏移，
// 防止 WSARecvMsg / WSASendMsg / GetAdaptersAddresses / ShellExecuteExW 发生内存错位。
func TestWindowsAMD64StructLayouts(t *testing.T) {
	if got := unsafe.Sizeof(wsaBuf{}); got != 16 {
		t.Fatalf("sizeof(wsaBuf) = %d, want 16", got)
	}
	if got := unsafe.Offsetof(wsaBuf{}.Buf); got != 8 {
		t.Fatalf("offsetof(wsaBuf.Buf) = %d, want 8", got)
	}

	if got := unsafe.Sizeof(wsaMsg{}); got != 56 {
		t.Fatalf("sizeof(wsaMsg) = %d, want 56", got)
	}
	if got := unsafe.Offsetof(wsaMsg{}.Buffers); got != 16 {
		t.Fatalf("offsetof(wsaMsg.Buffers) = %d, want 16", got)
	}
	if got := unsafe.Offsetof(wsaMsg{}.Control); got != 32 {
		t.Fatalf("offsetof(wsaMsg.Control) = %d, want 32", got)
	}
	if got := unsafe.Offsetof(wsaMsg{}.Flags); got != 48 {
		t.Fatalf("offsetof(wsaMsg.Flags) = %d, want 48", got)
	}

	if got := unsafe.Sizeof(wsaCMsgHdr{}); got != 16 {
		t.Fatalf("sizeof(wsaCMsgHdr) = %d, want 16", got)
	}
	if got := unsafe.Offsetof(wsaCMsgHdr{}.Level); got != 8 {
		t.Fatalf("offsetof(wsaCMsgHdr.Level) = %d, want 8", got)
	}
	if got := unsafe.Offsetof(wsaCMsgHdr{}.Type); got != 12 {
		t.Fatalf("offsetof(wsaCMsgHdr.Type) = %d, want 12", got)
	}

	if got := unsafe.Sizeof(winInPktInfo{}); got != 8 {
		t.Fatalf("sizeof(winInPktInfo) = %d, want 8", got)
	}
	if got := unsafe.Offsetof(winInPktInfo{}.IfIndex); got != 4 {
		t.Fatalf("offsetof(winInPktInfo.IfIndex) = %d, want 4", got)
	}
	if got := wsaCMsgLen(unsafe.Sizeof(winInPktInfo{})); got != 24 {
		t.Fatalf("wsaCMsgLen(IN_PKTINFO) = %d, want 24", got)
	}
	if got := wsaCMsgSpace(unsafe.Sizeof(winInPktInfo{})); got != 24 {
		t.Fatalf("wsaCMsgSpace(IN_PKTINFO) = %d, want 24", got)
	}

	if got := unsafe.Offsetof(ipAdapterAddressesLH{}.FriendlyName); got != 0x48 {
		t.Fatalf("offsetof(FriendlyName) = 0x%x, want 0x48", got)
	}
	if got := unsafe.Offsetof(ipAdapterAddressesLH{}.Flags); got != 0x5c {
		t.Fatalf("offsetof(Flags) = 0x%x, want 0x5c", got)
	}
	if got := unsafe.Offsetof(ipAdapterAddressesLH{}.OperStatus); got != 0x68 {
		t.Fatalf("offsetof(OperStatus) = 0x%x, want 0x68", got)
	}
	if got := unsafe.Offsetof(ipAdapterAddressesLH{}.FirstGatewayAddress); got != 0xd0 {
		t.Fatalf("offsetof(FirstGatewayAddress) = 0x%x, want 0xd0", got)
	}

	if got := unsafe.Sizeof(shellExecuteInfoW{}); got != 112 {
		t.Fatalf("sizeof(shellExecuteInfoW) = %d, want 112", got)
	}
	if got := unsafe.Offsetof(shellExecuteInfoW{}.hProcess); got != 0x68 {
		t.Fatalf("offsetof(shellExecuteInfoW.hProcess) = 0x%x, want 0x68", got)
	}
}
