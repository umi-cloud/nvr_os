package config

import (
	"os"
	"path/filepath"
	"testing"

	"factory-pc/internal/dhcpserver"
)

func TestLoadDHCPDefaultsAndValidation(t *testing.T) {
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

	t.Run("enabled dhcp requires interface", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "factory-pc.yaml")
		if err := os.WriteFile(p, []byte("dhcp:\n  enabled: true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatalf("expected error when dhcp.enabled=true and dhcp.interface is empty")
		}
	})

	t.Run("valid enabled dhcp config passes", func(t *testing.T) {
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
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if !cfg.DHCP.Enabled || cfg.DHCP.Interface != "Ethernet 2" || cfg.DHCP.LeaseSec != 1800 {
			t.Fatalf("unexpected dhcp config: %+v", cfg.DHCP)
		}
	})

	t.Run("invalid pool range rejected when enabled", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "factory-pc.yaml")
		raw := `
dhcp:
  enabled: true
  interface: "Ethernet 2"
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
