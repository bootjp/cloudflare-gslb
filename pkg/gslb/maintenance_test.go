package gslb

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

func TestPauseResumeWithEmptyDNSIgnoresPriorDaemonPriority(t *testing.T) {
	const primary = "192.0.2.1"
	const backup = "192.0.2.2"
	origin := config.OriginConfig{
		Name: "www.example.com", ZoneName: "default", RecordType: "A",
		PriorityFailoverIPs: []string{primary}, FailoverIPs: []string{backup},
		ReturnToPriority: false,
	}
	ctx := context.Background()
	for _, mode := range []string{"daemon", "oneshot"} {
		t.Run(mode, func(t *testing.T) {
			service, client := createTestService(origin)
			current := backup
			client.GetDNSRecordsFunc = func(context.Context, string, string) ([]dns.RecordResponse, error) {
				if current == "" {
					return nil, nil
				}
				return []dns.RecordResponse{{ID: "active", Content: current, Type: dns.RecordResponseTypeA}}, nil
			}
			client.DeleteDNSRecordFunc = func(_ context.Context, id string) error {
				if id != "active" {
					return errors.New("unexpected record to delete")
				}
				current = ""
				return nil
			}
			client.ReplaceRecordsFunc = func(_ context.Context, _, _ string, values []string) error {
				if len(values) != 1 {
					return errors.New("expected a single healthy IP")
				}
				current = values[0]
				return nil
			}

			down := hcmock.NewCheckerMock(func(ip string) error {
				if ip == backup {
					return nil
				}
				return errors.New("primary down")
			})
			if err := service.reconcileOrigin(ctx, origin, down); err != nil {
				t.Fatal(err)
			}
			if err := service.checkIPWithMaintenance(ctx, origin, down, priority.State{Paused: []string{backup}}); err != nil || current != "" {
				t.Fatalf("stop did not withdraw backup: %q, %v", current, err)
			}
			if mode == "oneshot" {
				fresh, _ := createTestService(origin)
				service.originStatus = fresh.originStatus
			}
			recovered := hcmock.NewCheckerMock(func(ip string) error {
				if ip == primary {
					return nil
				}
				return errors.New("backup down")
			})
			if err := service.reconcileOrigin(ctx, origin, recovered); err != nil || current != primary {
				t.Fatalf("DNS after resume = %q, error = %v; want %s", current, err, primary)
			}
		})
	}
}

func TestPausedIPWithdrawalReportsReplacementAndDeletionErrors(t *testing.T) {
	const paused = "192.0.2.1"
	const healthy = "192.0.2.2"
	for _, deleteFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleteFails=%t", deleteFails), func(t *testing.T) {
			origin := config.OriginConfig{
				Name: "www.example.com", ZoneName: "default", RecordType: "A",
				PriorityFailoverIPs: []string{paused}, FailoverIPs: []string{healthy},
			}
			service, client := createTestService(origin)
			client.GetDNSRecordsFunc = func(context.Context, string, string) ([]dns.RecordResponse, error) {
				return []dns.RecordResponse{{ID: "paused", Content: paused}}, nil
			}
			replaceErr := errors.New("publish replacement failed")
			client.ReplaceRecordsFunc = func(_ context.Context, _, _ string, values []string) error {
				if !slices.Equal(values, []string{healthy}) {
					t.Errorf("replacement IPs = %v", values)
				}
				return replaceErr
			}
			deleteErr := errors.New("delete paused IP failed")
			deleted := false
			client.DeleteDNSRecordFunc = func(_ context.Context, id string) error {
				deleted = id == "paused"
				if deleteFails {
					return deleteErr
				}
				return nil
			}
			checker := hcmock.NewCheckerMock(func(string) error { return nil })
			err := service.checkIPWithMaintenance(context.Background(), origin, checker, priority.State{Paused: []string{paused}})
			if !deleted || !errors.Is(err, replaceErr) || errors.Is(err, deleteErr) != deleteFails {
				t.Fatalf("delete attempted=%t, errors=%v", deleted, err)
			}
		})
	}
}
