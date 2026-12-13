package sshclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Runner 抽象主板 SSH 执行能力，便于单测使用 mock 替换。
type Runner interface {
	Exec(ctx context.Context, cmd string) (stdout, stderr string, err error)
	Close() error
}

// Dialer 负责根据 IP 建立到主板的 SSH 连接。
type Dialer interface {
	Dial(ctx context.Context, ip string) (Runner, error)
}

// SSHDialer 基于 golang.org/x/crypto/ssh 的产线拨号器。
// 产线换板同 IP 必然更换主机密钥，故意使用 InsecureIgnoreHostKey 避免 known_hosts 冲突。
type SSHDialer struct {
	User    string
	Port    int
	KeyPath string
	Timeout time.Duration
}

// Dial 建立 SSH 连接并返回 Runner。
func (d *SSHDialer) Dial(ctx context.Context, ip string) (Runner, error) {
	if strings.TrimSpace(d.KeyPath) == "" {
		return nil, errors.New("未配置 ssh_key_path（产线 SSH 私钥路径）")
	}
	keyBytes, err := os.ReadFile(d.KeyPath)
	if err != nil {
		return nil, fmt.Errorf("读取 SSH 私钥失败: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("解析 SSH 私钥失败: %w", err)
	}
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	port := d.Port
	if port <= 0 {
		port = 22
	}
	user := d.User
	if user == "" {
		user = "root"
	}
	addr := net.JoinHostPort(strings.TrimSpace(ip), fmt.Sprintf("%d", port))
	dialer := &net.Dialer{Timeout: timeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("TCP 连接 %s 失败: %w", addr, err)
	}
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // 产线换板同 IP 忽略主机密钥变更
		Timeout:         timeout,
	}
	c, chans, reqs, err := ssh.NewClientConn(rawConn, addr, cfg)
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("SSH 握手 %s 失败: %w", addr, err)
	}
	return &sshRunner{client: ssh.NewClient(c, chans, reqs)}, nil
}

type sshRunner struct {
	client *ssh.Client
}

func (r *sshRunner) Exec(ctx context.Context, cmd string) (string, string, error) {
	sess, err := r.client.NewSession()
	if err != nil {
		return "", "", fmt.Errorf("创建 SSH 会话失败: %w", err)
	}
	defer sess.Close()

	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(cmd)
	}()

	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		return stdout.String(), stderr.String(), ctx.Err()
	case err := <-done:
		return stdout.String(), stderr.String(), err
	}
}

func (r *sshRunner) Close() error {
	if r.client == nil {
		return nil
	}
	return r.client.Close()
}

// Discover 发现产线内开放 TCP 22 的目标 IP：优先返回配置的 targetIP，否则并发扫描 scanCIDRs。
func Discover(ctx context.Context, targetIP string, scanCIDRs []string, port int) ([]string, error) {
	if ip := strings.TrimSpace(targetIP); ip != "" {
		return []string{ip}, nil
	}
	if len(scanCIDRs) == 0 {
		return nil, errors.New("未配置 target_ip 或 scan_cidrs")
	}
	if port <= 0 {
		port = 22
	}
	var candidates []string
	for _, cidr := range scanCIDRs {
		ips, err := expandCIDR(strings.TrimSpace(cidr))
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, ips...)
	}
	const maxWorkers = 64
	sem := make(chan struct{}, maxWorkers)
	var mu sync.Mutex
	var found []string
	var wg sync.WaitGroup
	for _, ip := range candidates {
		ip := ip
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			d := net.Dialer{Timeout: 250 * time.Millisecond}
			conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, fmt.Sprintf("%d", port)))
			if err == nil {
				_ = conn.Close()
				mu.Lock()
				found = append(found, ip)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	sort.Strings(found)
	return found, nil
}

func expandCIDR(cidr string) ([]string, error) {
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, fmt.Errorf("无效网段 %q: %w", cidr, err)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("仅支持 IPv4 网段扫描: %q", cidr)
	}
	ones, bits := ipNet.Mask.Size()
	if bits-ones > 10 {
		return nil, fmt.Errorf("网段 %q 过大（最多支持 /22 及以上子网）", cidr)
	}
	var out []string
	for cur := ip4.Mask(ipNet.Mask); ipNet.Contains(cur); incIP(cur) {
		out = append(out, cur.String())
	}
	// 去掉网络地址与广播地址
	if len(out) > 2 {
		out = out[1 : len(out)-1]
	}
	return out, nil
}

func incIP(ip net.IP) {
	for i := len(ip) - 1; i >= 0; i-- {
		ip[i]++
		if ip[i] != 0 {
			break
		}
	}
}
