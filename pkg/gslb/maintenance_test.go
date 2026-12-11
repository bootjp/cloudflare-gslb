package gslb

import (
	"context"
	"errors"
	"testing"

	"github.com/bootjp/cloudflare-gslb/config"
	hcmock "github.com/bootjp/cloudflare-gslb/pkg/healthcheck/mock"
	"github.com/bootjp/cloudflare-gslb/pkg/priority"
	"github.com/cloudflare/cloudflare-go/v7/dns"
)

func TestWithdrawPausedIPWithoutHealthyReplacement(t *testing.T) {
	origin := config.OriginConfig{
		Name: "www.example.com", ZoneName: "default", RecordType: "A",
		PriorityFailoverIPs: []string{"192.0.2.1"},
		FailoverIPs:         []string{"192.0.2.2"},
	}
	service, client := createTestService(origin)
	client.GetDNSRecordsFunc = func(context.Context, string, string) ([]dns.RecordResponse, error) {
		return []dns.RecordResponse{{ID: "paused", Content: "192.0.2.1", Type: dns.RecordResponseTypeA}}, nil
	}
	deleted := ""
	client.DeleteDNSRecordFunc = func(_ context.Context, id string) error {
		deleted = id
		return nil
	}
	checker := hcmock.NewCheckerMock(func(ip string) error {
		if ip != "192.0.2.2" {
			t.Errorf("unexpected probe of %s", ip)
		}
		return errors.New("health check failed")
	})
	if err := service.checkIPWithMaintenance(context.Background(), origin, checker, priority.State{Paused: []string{"192.0.2.1"}}); err != nil {
		t.Fatal(err)
	}
	if deleted != "paused" {
		t.Fatalf("paused IP still published: deleted record %q", deleted)
	}
}
