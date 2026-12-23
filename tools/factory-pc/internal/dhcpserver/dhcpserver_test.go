package dhcpserver

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

type mockPacket struct {
	raw     []byte
	ifIndex uint32
	srcIP   net.IP
}

type sentPacket struct {
	raw     []byte
	dstIP   net.IP
	dstPort int
}

type mockConn struct {
	rx     chan mockPacket
	mu     sync.Mutex
	tx     []sentPacket
	txCh   chan sentPacket
	closed bool
}

func newMockConn() *mockConn {
	return &mockConn{
		rx:   make(chan mockPacket, 16),
		txCh: make(chan sentPacket, 16),
	}
}

func (c *mockConn) Recv(ctx context.Context) ([]byte, uint32, net.IP, error) {
	select {
	case <-ctx.Done():
		return nil, 0, nil, ctx.Err()
	case p, ok := <-c.rx:
		if !ok {
			return nil, 0, nil, net.ErrClosed
		}
		return p.raw, p.ifIndex, p.srcIP, nil
	}
}

func (c *mockConn) Send(pkt []byte, dstIP net.IP, dstPort int) error {
	sp := sentPacket{
		raw:     append([]byte(nil), pkt...),
		dstIP:   append(net.IP(nil), dstIP...),
		dstPort: dstPort,
	}
	c.mu.Lock()
	c.tx = append(c.tx, sp)
	c.mu.Unlock()
	select {
	case c.txCh <- sp:
	default:
	}
	return nil
}

func (c *mockConn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.rx)
	}
	c.mu.Unlock()
	return nil
}

func buildClientPacket(msgType byte, xid uint32, mac net.HardwareAddr, ciaddr, reqIP, serverID net.IP, clientID []byte, hostname string) []byte {
	buf := make([]byte, 240)
	buf[0] = opBootRequest
	buf[1] = htypeEthernet
	buf[2] = hlenEthernet
	binary.BigEndian.PutUint32(buf[4:8], xid)
	if ciaddr != nil {
		copy(buf[12:16], ciaddr.To4())
	}
	copy(buf[28:34], mac)
	copy(buf[236:240], dhcpMagicCookie[:])

	addOpt := func(code byte, val []byte) {
		buf = append(buf, code, byte(len(val)))
		buf = append(buf, val...)
	}
	addOpt(optMessageType, []byte{msgType})
	if reqIP != nil {
		addOpt(optRequestedIP, reqIP.To4())
	}
	if serverID != nil {
		addOpt(optServerID, serverID.To4())
	}
	if len(clientID) > 0 {
		addOpt(optClientID, clientID)
	}
	if hostname != "" {
		addOpt(optHostName, []byte(hostname))
	}
	buf = append(buf, optEnd)
	return buf
}

func TestValidateOptions(t *testing.T) {
	valid := Options{
		Interface:  "以太网 2",
		ServerIP:   "192.168.10.1",
		SubnetMask: "255.255.255.0",
		PoolStart:  "192.168.10.100",
		PoolEnd:    "192.168.10.200",
		LeaseSec:   3600,
	}
	if _, err := ValidateOptions(valid); err != nil {
		t.Fatalf("expected valid options, got %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Options)
	}{
		{"server_ip_in_pool", func(o *Options) { o.ServerIP = "192.168.10.150" }},
		{"pool_out_of_subnet", func(o *Options) { o.PoolEnd = "192.168.11.200" }},
		{"pool_reversed", func(o *Options) { o.PoolStart, o.PoolEnd = "192.168.10.200", "192.168.10.100" }},
		{"pool_has_broadcast", func(o *Options) { o.PoolEnd = "192.168.10.255" }},
		{"lease_too_short", func(o *Options) { o.LeaseSec = 10 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := valid
			tc.mutate(&o)
			if _, err := ValidateOptions(o); err == nil {
				t.Fatalf("case %s: expected validation error, got nil", tc.name)
			}
		})
	}
}

func TestDHCPProtocolLifecycleAndIfIndexFilter(t *testing.T) {
	parsed, err := ValidateOptions(Options{
		Interface:  "eth-direct",
		ServerIP:   "192.168.10.1",
		SubnetMask: "255.255.255.0",
		PoolStart:  "192.168.10.100",
		PoolEnd:    "192.168.10.105",
		LeaseSec:   3600,
	})
	if err != nil {
		t.Fatal(err)
	}

	conn := newMockConn()
	srv := NewServer(parsed, 7, conn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.Start(ctx)
	defer srv.Stop()

	mac := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0x01, 0x02, 0x03}
	cid := append([]byte{0x01}, mac...)

	// 1. 来自非目标网卡（ifIndex=99）或缺失 IP_PKTINFO（ifIndex=0，fail-closed）的报文必须被静默丢弃
	for _, badIf := range []uint32{99, 0} {
		conn.rx <- mockPacket{
			raw:     buildClientPacket(MsgDiscover, 0x1111+badIf, mac, nil, nil, nil, cid, "corp-pc"),
			ifIndex: badIf,
		}
		select {
		case sp := <-conn.txCh:
			t.Fatalf("unexpected reply to bad ifIndex=%d: %+v", badIf, sp)
		case <-time.After(40 * time.Millisecond):
		}
	}

	// 2. 目标网卡 DISCOVER -> OFFER
	conn.rx <- mockPacket{
		raw:     buildClientPacket(MsgDiscover, 0x2222, mac, nil, nil, nil, cid, "UMI-5DCCCD"),
		ifIndex: 7,
	}
	offerRaw := <-conn.txCh
	if !offerRaw.dstIP.Equal(net.IPv4bcast) || offerRaw.dstPort != 68 {
		t.Fatalf("OFFER dst = %s:%d, want 255.255.255.255:68", offerRaw.dstIP, offerRaw.dstPort)
	}
	offer, err := ParsePacket(offerRaw.raw)
	if err != nil {
		t.Fatalf("parse OFFER: %v", err)
	}
	if offer.MessageType() != MsgOffer {
		t.Fatalf("msg type = %d, want OFFER", offer.MessageType())
	}
	if offer.YIAddr.String() != "192.168.10.100" {
		t.Fatalf("offered IP = %s, want 192.168.10.100", offer.YIAddr)
	}
	if router := net.IP(offer.Options[optRouter]); !router.Equal(net.ParseIP("192.168.10.1")) {
		t.Fatalf("Option 3 Router = %v, want 192.168.10.1", router)
	}
	if _, hasDNS := offer.Options[6]; hasDNS {
		t.Fatalf("Option 6 DNS must not be sent")
	}

	// 3. REQUEST -> ACK（提交租约并写入 ActiveIPs）
	conn.rx <- mockPacket{
		raw:     buildClientPacket(MsgRequest, 0x2223, mac, nil, offer.YIAddr, net.ParseIP("192.168.10.1"), cid, "UMI-5DCCCD"),
		ifIndex: 7,
	}
	ackRaw := <-conn.txCh
	ack, err := ParsePacket(ackRaw.raw)
	if err != nil {
		t.Fatalf("parse ACK: %v", err)
	}
	if ack.MessageType() != MsgAck || ack.YIAddr.String() != "192.168.10.100" {
		t.Fatalf("unexpected ACK: type=%d ip=%s", ack.MessageType(), ack.YIAddr)
	}
	if ips := srv.leases.ActiveIPs(); len(ips) != 1 || ips[0] != "192.168.10.100" {
		t.Fatalf("ActiveIPs = %v, want [192.168.10.100]", ips)
	}

	// 4. 请求非法网段 IP -> NAK
	conn.rx <- mockPacket{
		raw:     buildClientPacket(MsgRequest, 0x2224, mac, nil, net.ParseIP("10.0.0.55"), net.ParseIP("192.168.10.1"), cid, ""),
		ifIndex: 7,
	}
	nakRaw := <-conn.txCh
	nak, err := ParsePacket(nakRaw.raw)
	if err != nil {
		t.Fatalf("parse NAK: %v", err)
	}
	if nak.MessageType() != MsgNak {
		t.Fatalf("expected NAK for out-of-pool IP, got %d", nak.MessageType())
	}

	// 5. 同 MAC 再次 DISCOVER 粘性复用原 IP
	conn.rx <- mockPacket{
		raw:     buildClientPacket(MsgDiscover, 0x2225, mac, nil, nil, nil, cid, "UMI-5DCCCD"),
		ifIndex: 7,
	}
	stickyRaw := <-conn.txCh
	sticky, _ := ParsePacket(stickyRaw.raw)
	if sticky.YIAddr.String() != "192.168.10.100" {
		t.Fatalf("sticky IP = %s, want 192.168.10.100", sticky.YIAddr)
	}

	// 6. RELEASE 后租约清空
	conn.rx <- mockPacket{
		raw:     buildClientPacket(MsgRelease, 0x2226, mac, net.ParseIP("192.168.10.100"), nil, net.ParseIP("192.168.10.1"), cid, ""),
		ifIndex: 7,
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if len(srv.leases.ActiveIPs()) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ips := srv.leases.ActiveIPs(); len(ips) != 0 {
		t.Fatalf("expected empty leases after RELEASE, got %v", ips)
	}
}

func TestManagerGatewayProtection(t *testing.T) {
	mgr := NewManager(Options{})
	mgr.ListNICsFn = func() ([]NICInfo, error) {
		return []NICInfo{
			{
				Name:       "以太网",
				Index:      3,
				Up:         true,
				IPv4s:      []string{"192.168.10.1/24"},
				HasGateway: true,
				Gateways:   []string{"192.168.10.254"},
			},
		}, nil
	}
	mgr.OpenConnFn = func(ifIndex uint32, serverIP net.IP, subnetMask net.IPMask) (PacketConn, error) {
		return newMockConn(), nil
	}

	req := Options{
		Interface:  "以太网",
		ServerIP:   "192.168.10.1",
		SubnetMask: "255.255.255.0",
		PoolStart:  "192.168.10.100",
		PoolEnd:    "192.168.10.200",
		LeaseSec:   3600,
	}

	err := mgr.Start(context.Background(), req)
	var gwErr *GatewayBlockedError
	if !errors.As(err, &gwErr) {
		t.Fatalf("expected GatewayBlockedError, got %v", err)
	}

	// 显式二次确认 force_allow_gateway=true 后允许启动
	req.ForceAllowGateway = true
	if err := mgr.Start(context.Background(), req); err != nil {
		t.Fatalf("expected start success with ForceAllowGateway=true, got %v", err)
	}
	defer mgr.Stop()
	if !mgr.Status().Running {
		t.Fatalf("expected DHCP running")
	}
}

func TestLeaseTableLRUEvictionAndClear(t *testing.T) {
	parsed, err := ValidateOptions(Options{
		Interface:  "eth-direct",
		ServerIP:   "192.168.10.1",
		SubnetMask: "255.255.255.0",
		PoolStart:  "192.168.10.100",
		PoolEnd:    "192.168.10.101", // 仅 2 个 IP 的小池子，验证满池 LRU 回收
		LeaseSec:   3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	tbl := NewLeaseTable(parsed)
	tbl.now = func() time.Time { return now }

	mac1 := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x01}
	mac2 := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x02}
	mac3 := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x03}

	ip1, ok := tbl.Offer(mac1, nil, nil, "b1")
	if !ok || ip1.String() != "192.168.10.100" {
		t.Fatalf("offer1=%v ok=%v", ip1, ok)
	}
	if _, ok := tbl.Request(mac1, nil, ip1, "b1"); !ok {
		t.Fatal("request1 failed")
	}

	now = now.Add(10 * time.Second)
	ip2, ok := tbl.Offer(mac2, nil, nil, "b2")
	if !ok || ip2.String() != "192.168.10.101" {
		t.Fatalf("offer2=%v ok=%v", ip2, ok)
	}
	if _, ok := tbl.Request(mac2, nil, ip2, "b2"); !ok {
		t.Fatal("request2 failed")
	}

	// 地址池全满时第 3 台新板应回收最早到期的 .100（mac1）
	now = now.Add(10 * time.Second)
	ip3, ok := tbl.Offer(mac3, nil, nil, "b3")
	if !ok || ip3.String() != "192.168.10.100" {
		t.Fatalf("expected LRU eviction of 192.168.10.100, got ip=%v ok=%v", ip3, ok)
	}

	tbl.Clear()
	if got := tbl.ActiveIPs(); len(got) != 0 {
		t.Fatalf("expected empty active IPs after Clear, got %v", got)
	}
}

// 回归测试（P1-7）：地址池满时并发两次 Offer，第 2 次必须按 updatedAt 淘汰较老的已提交租约，
// 绝不能抢占第 1 次刚发出（60s expiresAt 更短）的未提交 OFFER。
func TestLeaseTableFullPoolConcurrentOffersKeepUncommittedOffer(t *testing.T) {
	parsed, err := ValidateOptions(Options{
		Interface:  "eth-direct",
		ServerIP:   "192.168.10.1",
		SubnetMask: "255.255.255.0",
		PoolStart:  "192.168.10.100",
		PoolEnd:    "192.168.10.101",
		LeaseSec:   3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	tbl := NewLeaseTable(parsed)
	tbl.now = func() time.Time { return now }

	mac1 := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x01, 0x01}
	mac2 := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x01, 0x02}
	mac3 := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x01, 0x03}
	mac4 := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x01, 0x04}

	ip1, _ := tbl.Offer(mac1, nil, nil, "b1")
	_, _ = tbl.Request(mac1, nil, ip1, "b1")
	now = now.Add(10 * time.Second)
	ip2, _ := tbl.Offer(mac2, nil, nil, "b2")
	_, _ = tbl.Request(mac2, nil, ip2, "b2")

	// mac3 并发 DISCOVER（未提交，expiresAt=+60s，但 updatedAt 最新）
	now = now.Add(10 * time.Second)
	ip3, ok := tbl.Offer(mac3, nil, nil, "b3")
	if !ok || ip3.String() != "192.168.10.100" {
		t.Fatalf("mac3 should evict oldest mac1(.100), got %v ok=%v", ip3, ok)
	}
	// mac4 紧接着 DISCOVER，必须淘汰更老的 mac2(.101)，不能抢走 mac3 刚拿到的 .100
	now = now.Add(1 * time.Second)
	ip4, ok := tbl.Offer(mac4, nil, nil, "b4")
	if !ok || ip4.String() != "192.168.10.101" {
		t.Fatalf("mac4 must evict older mac2(.101), not fresh uncommitted mac3(.100), got %v ok=%v", ip4, ok)
	}
	// mac3 随后发 REQUEST 必须成功提交 .100
	if got, ok := tbl.Request(mac3, nil, ip3, "b3"); !ok || got.String() != "192.168.10.100" {
		t.Fatalf("mac3 Request after concurrent mac4 Offer failed: ip=%v ok=%v", got, ok)
	}
}
