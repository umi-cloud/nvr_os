package dhcpserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"runtime"
	"sync"
	"time"
)

// PacketConn 抽象单网卡绑定 UDP:67 报文收发，Windows 侧走 WSARecvMsg/WSASendMsg+IP_PKTINFO，
// 非 Windows 平台及单元测试可注入内存模拟实现。
type PacketConn interface {
	Recv(ctx context.Context) (pkt []byte, ifIndex uint32, srcIP net.IP, err error)
	Send(pkt []byte, dstIP net.IP, dstPort int) error
	Close() error
}

// OpenConnFunc 构造绑定到指定网卡索引、服务端 IP 与子网掩码的底层 UDP:67 连接。
type OpenConnFunc func(ifIndex uint32, serverIP net.IP, subnetMask net.IPMask) (PacketConn, error)

// Server 为单个运行中的 RFC 2131 DHCPv4 实例。
type Server struct {
	opts    ParsedOptions
	ifIndex uint32
	leases  *LeaseTable
	conn    PacketConn
	logger  *log.Logger

	cancel context.CancelFunc
	done   chan struct{}
}

// NewServer 构造并绑定底层连接；调用 Start 开始服务。
func NewServer(opts ParsedOptions, ifIndex uint32, conn PacketConn) *Server {
	return &Server{
		opts:    opts,
		ifIndex: ifIndex,
		leases:  NewLeaseTable(opts),
		conn:    conn,
		logger:  log.Default(),
		done:    make(chan struct{}),
	}
}

// Start 在后台协程启动收发循环。
func (s *Server) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	go s.serveLoop(ctx)
}

// Stop 优雅停止服务并释放 UDP:67 端口。
func (s *Server) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
	<-s.done
}

func (s *Server) serveLoop(ctx context.Context) {
	defer close(s.done)
	for {
		if ctx.Err() != nil {
			return
		}
		raw, recvIfIndex, _, err := s.conn.Recv(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		// 严格按网卡索引 fail-closed 过滤：非目标直通网卡或未解析到 IP_PKTINFO(0) 的报文一律静默丢弃，绝不污染公司网
		if s.ifIndex != 0 && recvIfIndex != s.ifIndex {
			continue
		}
		s.handleRawPacket(raw)
	}
}

func (s *Server) handleRawPacket(raw []byte) {
	req, err := ParsePacket(raw)
	if err != nil || req.Op != opBootRequest {
		return
	}
	msgType := req.MessageType()
	leaseSec := uint32(s.opts.LeaseDur.Seconds())

	switch msgType {
	case MsgDiscover:
		ip, ok := s.leases.Offer(req.CHAddr, req.ClientIDBytes(), req.RequestedIP(), req.Hostname())
		if !ok {
			s.logger.Printf("dhcp: 地址池已满，无法回应 %s 的 DISCOVER", req.CHAddr)
			return
		}
		reply := MarshalReply(req, MsgOffer, ip, s.opts.ServerIP, s.opts.SubnetMask, leaseSec, true)
		dst := replyDestination(req, MsgOffer)
		if err := s.conn.Send(reply, dst, 68); err != nil {
			s.logger.Printf("dhcp: 发送 OFFER (%s -> %s) 失败: %v", ip, dst, err)
		}

	case MsgRequest:
		// 若客户端携带 Server Identifier 且指向别的 DHCP 服务器，静默忽略
		if sid := req.ServerID(); sid != nil && !sid.Equal(s.opts.ServerIP) {
			return
		}
		reqIP := req.RequestedIP()
		if reqIP == nil || reqIP.IsUnspecified() {
			reqIP = req.CIAddr
		}
		ip, ok := s.leases.Request(req.CHAddr, req.ClientIDBytes(), reqIP, req.Hostname())
		if !ok {
			nak := MarshalReply(req, MsgNak, nil, s.opts.ServerIP, s.opts.SubnetMask, 0, false)
			_ = s.conn.Send(nak, net.IPv4bcast, 68)
			return
		}
		ack := MarshalReply(req, MsgAck, ip, s.opts.ServerIP, s.opts.SubnetMask, leaseSec, true)
		dst := replyDestination(req, MsgAck)
		if err := s.conn.Send(ack, dst, 68); err != nil {
			s.logger.Printf("dhcp: 发送 ACK (%s -> %s) 失败: %v", ip, dst, err)
		}

	case MsgRelease:
		if sid := req.ServerID(); sid != nil && !sid.Equal(s.opts.ServerIP) {
			return
		}
		s.leases.Release(req.CHAddr, req.ClientIDBytes(), req.CIAddr)

	case MsgDecline:
		if sid := req.ServerID(); sid != nil && !sid.Equal(s.opts.ServerIP) {
			return
		}
		s.leases.Decline(req.CHAddr, req.ClientIDBytes(), req.RequestedIP())

	case MsgInform:
		ack := MarshalReply(req, MsgAck, nil, s.opts.ServerIP, s.opts.SubnetMask, 0, false)
		dst := replyDestination(req, MsgInform)
		_ = s.conn.Send(ack, dst, 68)
	}
}

// Manager 供 Web 层与 main.go 统一管理内置 DHCP 服务的启停与状态查询。
type Manager struct {
	ListNICsFn      func() ([]NICInfo, error)
	OpenConnFn      OpenConnFunc
	SetupNICFn      func(nic, ip, mask string) SetupResult
	IsAdminFn       func() bool
	FirewallReadyFn func() bool

	mu         sync.RWMutex
	srv        *Server
	opts       Options
	ifIndex    uint32
	subnetCIDR string
	hasGW      bool
	gateways   []string
	startedAt  time.Time
	lastError  string
}

// NewManager 构造带默认平台实现的 DHCP 管理器。
func NewManager(defaultOpts Options) *Manager {
	if defaultOpts.ServerIP == "" {
		defaultOpts.ServerIP = DefaultServerIP
	}
	if defaultOpts.SubnetMask == "" {
		defaultOpts.SubnetMask = DefaultSubnetMask
	}
	if defaultOpts.PoolStart == "" {
		defaultOpts.PoolStart = DefaultPoolStart
	}
	if defaultOpts.PoolEnd == "" {
		defaultOpts.PoolEnd = DefaultPoolEnd
	}
	if defaultOpts.LeaseSec <= 0 {
		defaultOpts.LeaseSec = DefaultLeaseSec
	}
	return &Manager{
		ListNICsFn:      ListNICs,
		OpenConnFn:      openPlatformConn,
		SetupNICFn:      SetupNICAndFirewall,
		IsAdminFn:       IsAdmin,
		FirewallReadyFn: FirewallRulesReady,
		opts:            defaultOpts,
	}
}

// FirewallReady 只读检测本机直连防火墙规则是否已就绪。
func (m *Manager) FirewallReady() bool {
	fn := m.FirewallReadyFn
	if fn == nil {
		fn = FirewallRulesReady
	}
	return fn()
}

// ListNICs 查询本机非回环网卡列表。
func (m *Manager) ListNICs() ([]NICInfo, error) {
	fn := m.ListNICsFn
	if fn == nil {
		fn = ListNICs
	}
	return fn()
}

// SetupNIC 一键配置网卡静态 IP（gateway=none）并放行 Windows 防火墙。
func (m *Manager) SetupNIC(nic, ip, mask string) SetupResult {
	fn := m.SetupNICFn
	if fn == nil {
		fn = SetupNICAndFirewall
	}
	return fn(nic, ip, mask)
}

// Start 按指定网卡与参数启动内置 DHCPv4 服务。
func (m *Manager) Start(ctx context.Context, req Options) error {
	parsed, err := ValidateOptions(req)
	if err != nil {
		m.setLastError(err.Error())
		return err
	}
	if parsed.Interface == "" {
		err := errors.New("请先选择直通网卡")
		m.setLastError(err.Error())
		return err
	}

	nics, err := m.ListNICs()
	if err != nil {
		m.setLastError(err.Error())
		return fmt.Errorf("枚举网卡失败: %w", err)
	}
	var target *NICInfo
	for i := range nics {
		if nics[i].Name == parsed.Interface {
			target = &nics[i]
			break
		}
	}
	if target == nil {
		err := fmt.Errorf("未找到网卡 %q，请点击「刷新网卡」重试", parsed.Interface)
		m.setLastError(err.Error())
		return err
	}
	// 防误将 DHCP 发往公司网/外网
	if target.HasGateway && !req.ForceAllowGateway {
		gwErr := &GatewayBlockedError{Interface: target.Name, Gateways: append([]string(nil), target.Gateways...)}
		m.setLastError(gwErr.Error())
		return gwErr
	}
	if !target.HasIPv4(parsed.ServerIP.String()) {
		err := fmt.Errorf("网卡 %q 尚未配置静态 IP %s（当前 IP：%v），请先点击「配置网卡 IP 与防火墙」", target.Name, parsed.ServerIP.String(), target.IPv4s)
		m.setLastError(err.Error())
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.srv != nil {
		m.srv.Stop()
		m.srv = nil
	}

	openFn := m.OpenConnFn
	if openFn == nil {
		openFn = openPlatformConn
	}
	conn, err := openFn(target.Index, parsed.ServerIP, parsed.SubnetMask)
	if err != nil {
		m.lastError = err.Error()
		return err
	}

	srv := NewServer(parsed, target.Index, conn)
	srv.Start(ctx)

	m.srv = srv
	m.opts = Options{
		Interface:  target.Name,
		ServerIP:   parsed.ServerIP.String(),
		SubnetMask: net.IP(parsed.SubnetMask).String(),
		PoolStart:  parsed.PoolStart.String(),
		PoolEnd:    parsed.PoolEnd.String(),
		LeaseSec:   int(parsed.LeaseDur.Seconds()),
	}
	m.ifIndex = target.Index
	m.subnetCIDR = parsed.SubnetNet.String()
	m.hasGW = target.HasGateway
	m.gateways = append([]string(nil), target.Gateways...)
	m.startedAt = time.Now().UTC()
	m.lastError = ""
	return nil
}

// Stop 停止正在运行的内置 DHCPv4 服务。
func (m *Manager) Stop() {
	m.mu.Lock()
	srv := m.srv
	m.srv = nil
	m.mu.Unlock()
	if srv != nil {
		srv.Stop()
	}
}

// Status 返回当前 DHCP 服务完整状态。
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()

	isAdmin := false
	if m.IsAdminFn != nil {
		isAdmin = m.IsAdminFn()
	}
	st := Status{
		Running:    m.srv != nil,
		Interface:  m.opts.Interface,
		IfIndex:    m.ifIndex,
		ServerIP:   m.opts.ServerIP,
		SubnetMask: m.opts.SubnetMask,
		SubnetCIDR: m.subnetCIDR,
		PoolStart:  m.opts.PoolStart,
		PoolEnd:    m.opts.PoolEnd,
		LeaseSec:   m.opts.LeaseSec,
		HasGateway: m.hasGW,
		Gateways:   append([]string(nil), m.gateways...),
		LastError:  m.lastError,
		IsAdmin:    isAdmin,
		Platform:   runtime.GOOS,
		Leases:     []LeaseInfo{},
	}
	if m.srv != nil {
		st.Leases = m.srv.leases.Leases()
		st.LeaseCount = len(st.Leases)
		st.StartedAt = m.startedAt.Format(time.RFC3339)
	}
	return st
}

// ActiveIPs 返回当前活跃 DHCP 租约 IP（服务未运行时返回 nil）。
func (m *Manager) ActiveIPs() []string {
	m.mu.RLock()
	srv := m.srv
	m.mu.RUnlock()
	if srv == nil {
		return nil
	}
	return srv.leases.ActiveIPs()
}

// ClearLeases 清空当前运行中 DHCP 服务的全部租约记录。
func (m *Manager) ClearLeases() {
	m.mu.RLock()
	srv := m.srv
	m.mu.RUnlock()
	if srv != nil {
		srv.leases.Clear()
	}
}

// SubnetCIDR 返回当前运行中 DHCP 服务所在子网 CIDR（未运行时返回空）。
func (m *Manager) SubnetCIDR() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.srv == nil {
		return ""
	}
	return m.subnetCIDR
}

func (m *Manager) setLastError(msg string) {
	m.mu.Lock()
	m.lastError = msg
	m.mu.Unlock()
}
