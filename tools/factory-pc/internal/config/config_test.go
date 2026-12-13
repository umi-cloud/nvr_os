package config

import "testing"

func TestValidateLoopbackRedline(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config should be valid: %v", err)
	}
	cfg.ListenAddr = "0.0.0.0:18090"
	if err := cfg.Validate(); err == nil {
		t.Fatal("non-loopback listen_addr must be rejected")
	}
}
