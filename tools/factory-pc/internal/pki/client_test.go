package pki

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestFactorySignRetryTransientAndSkipBusinessErrors(t *testing.T) {
	t.Run("retries 502 then succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n < 3 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":"bad gateway"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(IssuedCertificate{
				CertificatePEM: "-----BEGIN CERTIFICATE-----\nOK\n-----END CERTIFICATE-----",
				CertificateSN:  "CERT-RETRY-OK",
			})
		}))
		defer ts.Close()

		cli, err := NewClient(ts.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		got, err := cli.FactorySign(context.Background(), []byte(`{"csr_pem":"CSR"}`), "tok-secret-123", []string{"02:aa:bb:cc:dd:01"})
		if err != nil {
			t.Fatalf("expected retry success, got err: %v", err)
		}
		if got.CertificateSN != "CERT-RETRY-OK" || attempts.Load() != 3 {
			t.Fatalf("unexpected result=%+v attempts=%d", got, attempts.Load())
		}
	})

	t.Run("does not retry 401 or 409", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusConflict} {
			var attempts atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"rejected"}`))
			}))
			cli, _ := NewClient(ts.URL, "")
			_, err := cli.FactorySign(context.Background(), []byte(`{"csr_pem":"CSR"}`), "tok-secret-456", nil)
			ts.Close()
			if err == nil {
				t.Fatalf("status %d expected error", status)
			}
			if attempts.Load() != 1 {
				t.Fatalf("status %d must not retry, got %d attempts", status, attempts.Load())
			}
			if strings.Contains(err.Error(), "tok-secret-456") {
				t.Fatalf("token leaked in error: %v", err)
			}
		}
	})

	t.Run("sanitizes token echoed in upstream error body", func(t *testing.T) {
		secret := "tok-echo-secret-789"
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"bad token ` + secret + `"}`))
		}))
		defer ts.Close()

		cli, err := NewClient(ts.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = cli.FactorySign(context.Background(), []byte(`{"csr_pem":"CSR"}`), secret, nil)
		if err == nil {
			t.Fatal("expected 400 error")
		}
		if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("token must be redacted in API error, got: %v", err)
		}
	})
}
