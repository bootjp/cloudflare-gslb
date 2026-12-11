package gslb

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"

	"github.com/bootjp/cloudflare-gslb/config"
	"github.com/bootjp/cloudflare-gslb/pkg/cloudflare"
	"github.com/bootjp/cloudflare-gslb/pkg/healthcheck"
	"github.com/bootjp/cloudflare-gslb/pkg/notifier"
	"github.com/bootjp/cloudflare-gslb/pkg/priority"
)

const recordTypeCNAME = "CNAME"

// checkCNAMEOrigin selects one healthy DNS target according to its priority.
func (s *Service) checkCNAMEOrigin(ctx context.Context, origin config.OriginConfig, checker healthcheck.Checker) error {
	return s.checkCNAMEWithMaintenance(ctx, origin, checker, cnameMaintenance{})
}

type cnameMaintenance struct {
	paused    priority.State
	withdrawn bool
	mark      func(context.Context, bool) error
}

func (s *Service) checkCNAMEWithMaintenance(ctx context.Context, origin config.OriginConfig, checker healthcheck.Checker, maintenance cnameMaintenance) error {
	client := s.getDNSClientForOrigin(origin)
	candidates := append([]config.CNAMETarget(nil), origin.CNAMETargets...)
	if len(candidates) == 0 {
		return fmt.Errorf("no CNAME candidates configured")
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Priority > candidates[j].Priority })
	state, err := s.readCNAMEState(ctx, origin, client, candidates, maintenance)
	if err != nil {
		return err
	}
	current, currentPriority, found := state.target, state.priority, state.set
	paused := func(target string) bool { return maintenance.paused.IsPaused(recordTypeCNAME, target) }
	eligible := slices.DeleteFunc(slices.Clone(candidates), func(group config.CNAMETarget) bool { return paused(group.Target) })
	selected, failures, err := selectCNAMETarget(ctx, origin, checker, eligible, currentPriority, found && !paused(current))
	if err != nil {
		return s.handleNoCNAME(ctx, origin, client, state, maintenance, err)
	}
	target := config.CanonicalDNSName(selected.Target)
	if err := s.applyCNAME(ctx, origin, client, state, target, maintenance); err != nil {
		return s.handleCNAMEWriteError(ctx, origin, client, state, maintenance, err)
	}
	if target == current || s.config.DryRun {
		return nil
	}
	log.Printf("Selected CNAME target %s priority=%d for %s", selected.Name, selected.Priority, origin.Name)
	s.sendNotifications(origin, []string{current}, []string{target}, "Switching CNAME target", selected.Priority == candidates[0].Priority, selected.Priority < candidates[0].Priority, currentPriority, selected.Priority, candidates[0].Priority, failures)
	return nil
}

func (s *Service) handleNoCNAME(ctx context.Context, origin config.OriginConfig, client cloudflare.DNSClientInterface, state cnameState, maintenance cnameMaintenance, probeErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if maintenance.paused.IsPaused(recordTypeCNAME, state.target) {
		return s.withdrawCNAME(ctx, origin, client, state, maintenance)
	}
	if maintenance.withdrawn && !state.set {
		return nil
	}
	return probeErr
}

func (s *Service) handleCNAMEWriteError(ctx context.Context, origin config.OriginConfig, client cloudflare.DNSClientInterface, state cnameState, maintenance cnameMaintenance, writeErr error) error {
	if maintenance.paused.IsPaused(recordTypeCNAME, state.target) && ctx.Err() == nil {
		return errors.Join(writeErr, s.withdrawCNAME(ctx, origin, client, state, maintenance))
	}
	return writeErr
}

func (s *Service) applyCNAME(ctx context.Context, origin config.OriginConfig, client cloudflare.DNSClientInterface, state cnameState, target string, maintenance cnameMaintenance) error {
	if s.config.DryRun {
		log.Printf("Dry run: would select CNAME target %s for %s", target, origin.Name)
		return nil
	}
	if target != state.target {
		if err := replaceCNAME(ctx, origin, client, state, target); err != nil {
			return err
		}
	}
	if maintenance.withdrawn {
		return maintenance.mark(ctx, false)
	}
	return nil
}

func replaceCNAME(ctx context.Context, origin config.OriginConfig, client cloudflare.DNSClientInterface, state cnameState, target string) error {
	if err := confirmCNAMEState(ctx, client, origin, state); err != nil {
		return err
	}
	if state.set {
		if _, err := client.UpdateDNSRecord(ctx, state.recordID, origin.Name, recordTypeCNAME, target); err != nil {
			return fmt.Errorf("update CNAME: %w", err)
		}
	} else if _, err := client.CreateDNSRecord(ctx, origin.Name, recordTypeCNAME, target); err != nil {
		return fmt.Errorf("restore CNAME: %w", err)
	}
	return confirmCNAMERecord(ctx, client, origin, target)
}

func (s *Service) withdrawCNAME(ctx context.Context, origin config.OriginConfig, client cloudflare.DNSClientInterface, state cnameState, maintenance cnameMaintenance) error {
	if s.config.DryRun {
		log.Printf("Dry run: would withdraw paused %s target %s", origin.Name, state.target)
		return nil
	}
	if err := confirmCNAMEState(ctx, client, origin, state); err != nil {
		return err
	}
	if err := maintenance.mark(ctx, true); err != nil {
		return err
	}
	if err := client.DeleteDNSRecord(ctx, state.recordID); err != nil {
		return err
	}
	return confirmCNAMEState(ctx, client, origin, cnameState{})
}

func selectCNAMETarget(ctx context.Context, origin config.OriginConfig, checker healthcheck.Checker, candidates []config.CNAMETarget, currentPriority int, currentSet bool) (config.CNAMETarget, []notifier.HealthCheckFailure, error) {
	var failures []notifier.HealthCheckFailure
	for _, group := range candidates {
		if err := ctx.Err(); err != nil {
			return config.CNAMETarget{}, failures, err
		}
		if !origin.ReturnToPriority && currentSet && group.Priority > currentPriority {
			continue
		}
		var err error
		if contextual, ok := checker.(interface {
			CheckContext(context.Context, string) error
		}); ok {
			err = contextual.CheckContext(ctx, group.ProbeURL)
		} else {
			err = checker.Check(group.ProbeURL)
		}
		if err == nil {
			return group, failures, nil
		}
		log.Printf("CNAME target probe failed origin=%s group=%s: %v", origin.Name, group.Name, err)
		failures = append(failures, notifier.HealthCheckFailure{TargetName: group.Name, Priority: group.Priority, IP: config.CanonicalDNSName(group.Target), Reason: err.Error()})
	}
	return config.CNAMETarget{}, failures, fmt.Errorf("no eligible CNAME candidate passed its health check")
}

type cnameState struct {
	recordID string
	proxied  bool
	target   string
	priority int
	set      bool
}

func (s *Service) readCNAMEState(ctx context.Context, origin config.OriginConfig, client cloudflare.DNSClientInterface, candidates []config.CNAMETarget, maintenance cnameMaintenance) (cnameState, error) {
	records, err := client.GetDNSRecords(ctx, origin.Name, recordTypeCNAME)
	if err != nil {
		return cnameState{}, fmt.Errorf("read current CNAME: %w", err)
	}
	if len(records) == 0 && (s.config.DryRun || maintenance.withdrawn) {
		return cnameState{}, nil
	}
	if len(records) != 1 {
		return cnameState{}, fmt.Errorf("expected one managed CNAME; migrate A/AAAA separately before enabling writes")
	}
	current := config.CanonicalDNSName(records[0].Content)
	if records[0].Proxied != origin.Proxied {
		return cnameState{}, fmt.Errorf("CNAME proxy drift; refusing DNS changes")
	}
	for _, group := range candidates {
		if config.CanonicalDNSName(group.Target) == current {
			return cnameState{recordID: records[0].ID, proxied: records[0].Proxied, target: current, priority: group.Priority, set: true}, nil
		}
	}
	if maintenance.paused.IsPaused(recordTypeCNAME, current) {
		return cnameState{recordID: records[0].ID, proxied: records[0].Proxied, target: current, set: true}, nil
	}
	return cnameState{}, fmt.Errorf("CNAME ownership drift; refusing DNS changes")
}
func confirmCNAMERecord(ctx context.Context, client cloudflare.DNSClientInterface, origin config.OriginConfig, target string) error {
	// DNS API acknowledgement alone does not prove the selected value was applied.
	confirmed, err := client.GetDNSRecords(ctx, origin.Name, recordTypeCNAME)
	if err != nil {
		return fmt.Errorf("read back CNAME: %w", err)
	}
	if len(confirmed) != 1 || config.CanonicalDNSName(confirmed[0].Content) != target || confirmed[0].Proxied != origin.Proxied {
		return fmt.Errorf("cname CNAME read-back mismatch")
	}
	return nil
}

// Recheck the snapshot after probes, then update only the original record ID.
// This is a drift guard, not an atomic compare-and-swap with the DNS provider.
func confirmCNAMEState(ctx context.Context, client cloudflare.DNSClientInterface, origin config.OriginConfig, before cnameState) error {
	records, err := client.GetDNSRecords(ctx, origin.Name, recordTypeCNAME)
	if err != nil {
		return fmt.Errorf("recheck CNAME before update: %w", err)
	}
	if !before.set && len(records) == 0 {
		return nil
	}
	if len(records) != 1 || records[0].ID != before.recordID || config.CanonicalDNSName(records[0].Content) != before.target || records[0].Proxied != before.proxied {
		return fmt.Errorf("CNAME changed during candidate probes; refusing DNS changes")
	}
	return nil
}

func cnameTargetName(origin config.OriginConfig, target string) string {
	if origin.RecordType != recordTypeCNAME {
		return ""
	}
	for _, candidate := range origin.CNAMETargets {
		if config.CanonicalDNSName(candidate.Target) == config.CanonicalDNSName(target) {
			return candidate.Name
		}
	}
	return ""
}
