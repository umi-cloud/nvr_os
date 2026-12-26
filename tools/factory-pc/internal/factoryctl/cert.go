package factoryctl

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (c *Controller) findNvrEdgeBin() (string, error) {
	if strings.TrimSpace(c.NvrEdgeBin) != "" {
		return c.NvrEdgeBin, nil
	}
	candidates := []string{
		filepath.Join(c.Paths.UserdataDir, "nvr", "bin", "nvr-edge"),
		c.Paths.InRoot("/usr/local/lib/nvr/nvr-edge"),
		c.Paths.InRoot("/usr/local/bin/nvr-edge"),
	}
	for _, cand := range candidates {
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand, nil
		}
	}
	return "", fmt.Errorf("nvr-edge binary not found")
}

// CSR 初始化或复用（--reuse）OP-TEE slot-a 密钥并输出 CSR JSON。
func (c *Controller) CSR(ctx context.Context, sn, mac1 string) (string, error) {
	if !c.isMounted(c.Paths.UserdataDir) {
		return "", fmt.Errorf("%s is not mounted", c.Paths.UserdataDir)
	}
	bin, err := c.findNvrEdgeBin()
	if err != nil {
		return "", err
	}
	sn = strings.ToUpper(strings.TrimSpace(sn))
	mac1 = strings.ToLower(strings.TrimSpace(mac1))
	if sn == "" && c.Vendor != nil && c.Vendor.Ready() {
		sn, _ = c.Vendor.ReadSN(ctx)
	}
	if mac1 == "" && c.Vendor != nil && c.Vendor.Ready() {
		mac1, _, _ = c.Vendor.ReadMACs(ctx)
	}
	if sn == "" {
		return "", fmt.Errorf("missing device SN (pass SN or provision first)")
	}
	args := []string{"cert", "init", "--work-dir", c.Paths.NVRWorkDir(), "--device-sn", sn, "--slot", "slot-a", "--reuse"}
	if c.Cfg == nil || c.Cfg.Capabilities.RequireTEE {
		args = append(args, "--require-tee")
	}
	if mac1 != "" {
		args = append(args, "--primary-mac", mac1)
	}
	out, stderr, err := c.runner().Run(ctx, bin, args...)
	if err != nil {
		return "", fmt.Errorf("nvr-edge cert init failed: %w (%s)", err, firstNonEmptyStr(stderr, out))
	}
	return out, nil
}

// CertInstall 安装签发证书与可选 CA 链并 fsync 落盘。
func (c *Controller) CertInstall(ctx context.Context, certFile, caFile, sn string) error {
	if !c.isMounted(c.Paths.UserdataDir) {
		return fmt.Errorf("%s is not mounted", c.Paths.UserdataDir)
	}
	bin, err := c.findNvrEdgeBin()
	if err != nil {
		return err
	}
	sn = strings.ToUpper(strings.TrimSpace(sn))
	if sn == "" && c.Vendor != nil && c.Vendor.Ready() {
		sn, _ = c.Vendor.ReadSN(ctx)
	}
	if sn == "" {
		return fmt.Errorf("missing device SN")
	}
	args := []string{"cert", "install", "--work-dir", c.Paths.NVRWorkDir(), "--device-sn", sn, "--slot", "slot-a", "--cert", certFile}
	if strings.TrimSpace(caFile) != "" {
		args = append(args, "--ca-chain", strings.TrimSpace(caFile))
	}
	if c.Cfg == nil || c.Cfg.Capabilities.RequireTEE {
		args = append(args, "--require-tee")
	}
	out, stderr, err := c.runner().Run(ctx, bin, args...)
	if err != nil {
		return fmt.Errorf("nvr-edge cert install failed: %w (%s)", err, firstNonEmptyStr(stderr, out))
	}
	SyncFS()
	_ = FsyncPath(c.Paths.UserdataDir)
	return nil
}

// CertVerify 校验当前槽设备证书、OP-TEE 私钥及根 CA 链一致性。
func (c *Controller) CertVerify(ctx context.Context, sn string) (string, error) {
	bin, err := c.findNvrEdgeBin()
	if err != nil {
		return "", err
	}
	sn = strings.ToUpper(strings.TrimSpace(sn))
	if sn == "" && c.Vendor != nil && c.Vendor.Ready() {
		sn, _ = c.Vendor.ReadSN(ctx)
	}
	if sn == "" {
		return "", fmt.Errorf("missing device SN")
	}
	rootCA := c.Paths.RootCAFile()
	if _, err := os.Stat(rootCA); err != nil {
		return "", fmt.Errorf("missing root CA chain: %s", rootCA)
	}
	args := []string{"cert", "verify", "--work-dir", c.Paths.NVRWorkDir(), "--device-sn", sn, "--root-ca", rootCA}
	if c.Cfg == nil || c.Cfg.Capabilities.RequireTEE {
		args = append(args, "--require-tee")
	}
	out, stderr, err := c.runner().Run(ctx, bin, args...)
	if err != nil {
		return "", fmt.Errorf("cert-verify failed: %w (%s)", err, firstNonEmptyStr(stderr, out))
	}
	return strings.TrimSpace(out), nil
}

// HasValidDeviceCert 检查 /userdata/nvr/certs/ 下是否存在至少一份可解析的合法 X.509 设备证书
// （供 boot 阶段 vendor_storage 超时时区分“已出货设备偶发慢探测”与“未出厂异常空板”）。
func HasValidDeviceCert(certsDir string) bool {
	info, err := os.Stat(certsDir)
	if err != nil || !info.IsDir() {
		return false
	}
	found := false
	_ = filepath.WalkDir(certsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || found || d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".crt" && ext != ".pem" {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil || len(raw) == 0 {
			return nil
		}
		if parseAnyX509Cert(raw) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func parseAnyX509Cert(raw []byte) bool {
	rest := raw
	for len(rest) > 0 {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			continue
		}
		// 跳过纯 CA 证书，只认叶子设备证书（或非自签/含 CN 的合法证书）
		if !cert.IsCA && cert.NotAfter.After(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)) {
			return true
		}
	}
	return false
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
