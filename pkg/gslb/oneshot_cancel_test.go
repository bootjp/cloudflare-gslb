package gslb

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bootjp/cloudflare-gslb/config"
)

func TestOneShotCancelsInFlightIPProbe(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
		}
		select {
		case <-request.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)

	// Route the configured IPs to a local server while retaining the real HTTP
	// checker and its request context.
	savedTransport := http.DefaultTransport
	transport := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}}
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = savedTransport }()

	origin := config.OriginConfig{
		Name: "www.example.com", ZoneName: "default", RecordType: "A",
		HealthCheck:         config.HealthCheck{Type: "http", Endpoint: "/health", Timeout: 300},
		PriorityFailoverIPs: []string{"192.0.2.1", "192.0.2.2"},
		FailoverIPs:         []string{"192.0.2.3"},
	}
	service, client := createTestService(origin)
	var writes atomic.Int32
	client.ReplaceRecordsFunc = func(context.Context, string, string, []string) error {
		writes.Add(1)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- service.RunOneShot(ctx) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("oneshot exited before the probe began: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP probe never reached the local server")
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("oneshot error = %v; want context cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("oneshot waited for the probe timeout after cancellation")
	}
	if requests.Load() != 1 || writes.Load() != 0 {
		t.Fatalf("requests = %d, writes = %d", requests.Load(), writes.Load())
	}
}
