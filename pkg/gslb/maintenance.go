package gslb

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"

	"github.com/bootjp/cloudflare-gslb/config"
	"github.com/bootjp/cloudflare-gslb/pkg/healthcheck"
	"github.com/bootjp/cloudflare-gslb/pkg/priority"
)

func (s *Service) checkMaintenance(ctx context.Context, record priority.Record, origin config.OriginConfig, state priority.State, checker healthcheck.Checker) error {
	if origin.RecordType == recordTypeCNAME {
		recoverMissing, err := s.priorityStore.CanRestoreCNAME(ctx, record)
		if err != nil {
			return err
		}
		return s.checkCNAMEWithMaintenance(ctx, origin, checker, cnameMaintenance{
			paused: state, recoverMissing: recoverMissing,
			registerRecovery: func(ctx context.Context) error {
				return s.priorityStore.RegisterCNAMERecovery(ctx, record)
			},
		})
	}
	if len(state.Paused) != 0 {
		return s.checkIPWithMaintenance(ctx, origin, checker, state)
	}
	return s.checkOrigin(ctx, origin, checker)
}

func (s *Service) checkIPWithMaintenance(ctx context.Context, origin config.OriginConfig, checker healthcheck.Checker, state priority.State) error {
	paused := func(target string) bool { return state.IsPaused(origin.RecordType, target) }
	origin.PriorityLevels = origin.EffectivePriorityLevels()
	origin.PriorityFailoverIPs = nil
	origin.FailoverIPs = nil
	for i := range origin.PriorityLevels {
		level := &origin.PriorityLevels[i]
		level.IPs = slices.DeleteFunc(slices.Clone(level.IPs), paused)
	}
	// Prefer a healthy replacement before withdrawing anything. Even if every
	// replacement is unhealthy or DNS replacement fails, remove paused values.
	replacementErr := s.checkIPCandidates(ctx, origin, checker, paused)
	if err := context.Cause(ctx); err != nil {
		return errors.Join(replacementErr, err)
	}
	client := s.getDNSClientForOrigin(origin)
	records, err := client.GetDNSRecords(ctx, origin.Name, origin.RecordType)
	if err != nil {
		return errors.Join(replacementErr, err)
	}
	failures := []error{replacementErr}
	for _, record := range records {
		if !paused(record.Content) {
			continue
		}
		if s.config.DryRun {
			log.Printf("Dry run: would withdraw paused %s target %s", origin.Name, record.Content)
			continue
		}
		if err := client.DeleteDNSRecord(ctx, record.ID); err != nil {
			failures = append(failures, fmt.Errorf("withdraw %s: %w", record.Content, err))
		}
	}
	return errors.Join(failures...)
}
