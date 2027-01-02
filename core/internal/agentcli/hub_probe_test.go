package agentcli_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

func TestProbeHubValidatesOnlineMaesGateHealth(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"version":"3.0.0"}`))
	}))
	defer healthy.Close()

	// 1. Full URL succeeds.
	got, err := agentcli.ProbeHub(context.Background(), nil, healthy.URL+"/")
	if err != nil || got != healthy.URL {
		t.Fatalf("ProbeHub(healthy) = %q, %v; want %q, nil", got, err, healthy.URL)
	}

	// 2. Bare host:port auto-prefixes http:// and succeeds.
	bare := strings.TrimPrefix(healthy.URL, "http://")
	gotBare, err := agentcli.ProbeHub(context.Background(), nil, bare)
	if err != nil || gotBare != healthy.URL {
		t.Fatalf("ProbeHub(bare=%q) = %q, %v; want %q, nil", bare, gotBare, err, healthy.URL)
	}

	// 3. Unreachable port is rejected with ErrHubUnreachable.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadURL := "http://" + ln.Addr().String()
	_ = ln.Close()
	if _, err := agentcli.ProbeHub(context.Background(), nil, deadURL); !errors.Is(err, agentcli.ErrHubUnreachable) {
		t.Fatalf("ProbeHub(dead) err = %v, want ErrHubUnreachable", err)
	}

	// 4. Random non-MaesGate HTTP server (200 HTML or ok=false) is rejected with ErrHubUnreachable.
	notHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>nginx</html>"))
	}))
	defer notHub.Close()
	if _, err := agentcli.ProbeHub(context.Background(), nil, notHub.URL); !errors.Is(err, agentcli.ErrHubUnreachable) {
		t.Fatalf("ProbeHub(non-hub HTML) err = %v, want ErrHubUnreachable", err)
	}

	// 5. Invalid URL syntax still returns ErrInvalidHub.
	if _, err := agentcli.ProbeHub(context.Background(), nil, "not a url"); !errors.Is(err, agentcli.ErrInvalidHub) {
		t.Fatalf("ProbeHub(invalid) err = %v, want ErrInvalidHub", err)
	}
}
