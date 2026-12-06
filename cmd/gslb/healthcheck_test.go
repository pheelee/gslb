package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbeHealth(t *testing.T) {
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("path = %q, want /health", r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for _, addr := range []string{net.JoinHostPort(host, port), ":" + port, "0.0.0.0:" + port} {
		t.Run(addr, func(t *testing.T) {
			if err := probeHealth(addr); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusFound} {
		status = code
		if err := probeHealth(server.Listener.Addr().String()); err == nil {
			t.Errorf("expected error for HTTP %d", code)
		}
	}
	server.Close()
	if err := probeHealth(net.JoinHostPort(host, port)); err == nil {
		t.Error("expected error for stopped server")
	}
	if err := probeHealth("invalid"); err == nil {
		t.Error("expected error for invalid address")
	}
}
