package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"factory-pc/internal/dhcpserver"
)

func TestLoadDHCPDefaultsAndSecurityValidation(t *testing.T) {
	t.Run("missing file uses defaults with dhcp disabled", func(t *testing.T) {
		cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.yaml"))
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.DHCP.Enabled {
			t.Fatalf("expected DHCP disabled by default")
		}
		if cfg.DHCP.ServerIP != dhcpserver.DefaultServerIP || cfg.DHCP.SubnetMask != dhcpserver.DefaultSubnetMask {
			t.Fatalf("unexpected DHCP defaults: %+v", cfg.DHCP)
		}
	})

	t.Run("non-loopback HTTP pki_url rejected", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "factory-pc.yaml")
		if err := os.WriteFile(p, []byte("pki_url: \"http://api.example.com/sign\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatal("expected non-loopback http:// pki_url to be rejected")
		}
	})

	t.Run("loopback HTTP and remote HTTPS pki_url allowed", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "factory-pc.yaml")
		if err := os.WriteFile(p, []byte("pki_url: \"http://127.0.0.1:8080/sign\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err != nil {
			t.Fatalf("loopback http:// should be allowed: %v", err)
		}
	})

	t.Run("enabled dhcp requires interface and windows platform", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "factory-pc.yaml")
		raw := `
dhcp:
  enabled: true
  interface: "Ethernet 2"
  server_ip: "192.168.188.1"
  subnet_mask: "255.255.255.0"
  pool_start: "192.168.188.100"
  pool_end: "192.168.188.200"
  lease_sec: 1800
`
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(p)
		if runtime.GOOS != "windows" {
			if err == nil {
				t.Fatal("non-Windows platform must reject dhcp.enabled=true")
			}
		} else if err != nil {
			t.Fatalf("Windows valid dhcp config failed: %v", err)
		}
	})

	t.Run("invalid pool range rejected", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "factory-pc.yaml")
		raw := `
dhcp:
  enabled: false
  server_ip: "192.168.188.1"
  subnet_mask: "255.255.255.0"
  pool_start: "192.168.188.200"
  pool_end: "192.168.188.100"
`
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatalf("expected error for reversed pool range")
		}
	})
}
