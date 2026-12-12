// Package priority shares maintenance priority overrides between GSLB processes.
package priority

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/bootjp/cloudflare-gslb/config"
)

var (
	ErrInvalidTarget = errors.New("target is not configured for this record")
	ErrConflict      = errors.New("priority order changed in another session")
	ErrInvalidOrder  = errors.New("order must contain every configured group exactly once")
	ErrConfigChanged = errors.New("configured groups changed since the override was saved")
)

type Group struct {
	Priority int
	Name     string
	Targets  []string
}

type Record struct {
	ID          string
	Origin      config.OriginConfig
	Groups      []Group
	fingerprint string
}

func Records(cfg *config.Config) ([]Record, error) {
	zones := make(map[string]string, len(cfg.CloudflareZoneIDs))
	for _, zone := range cfg.CloudflareZoneIDs {
		zones[zone.Name] = zone.ZoneID
	}
	records := make([]Record, 0, len(cfg.Origins))
	seen := make(map[string]bool, len(cfg.Origins))
	for _, origin := range cfg.Origins {
		zoneID := zones[origin.ZoneName]
		if zoneID == "" {
			return nil, fmt.Errorf("missing zone ID for origin %s", origin.Name)
		}
		record := newRecord(zoneID, origin)
		if seen[record.ID] {
			return nil, fmt.Errorf("duplicate DNS record %s (%s)", origin.Name, origin.RecordType)
		}
		seen[record.ID] = true
		records = append(records, record)
	}
	return records, nil
}

func newRecord(zoneID string, origin config.OriginConfig) Record {
	levels := origin.EffectivePriorityLevels()
	groups := make([]Group, 0, len(levels)+len(origin.CNAMETargets))
	for _, level := range levels {
		ips := slices.Clone(level.IPs)
		slices.Sort(ips)
		groups = append(groups, Group{Priority: level.Priority, Targets: ips})
	}
	for _, candidate := range origin.CNAMETargets {
		groups = append(groups, Group{Priority: candidate.Priority, Name: candidate.Name, Targets: []string{candidate.Target}})
	}
	slices.SortFunc(groups, func(a, b Group) int { return cmp.Compare(b.Priority, a.Priority) })
	id := digest([]string{zoneID, config.CanonicalDNSName(origin.Name), origin.RecordType})
	return Record{ID: id, Origin: origin, Groups: groups, fingerprint: digest(groups)}
}

func digest(value any) string {
	// The callers pass slices of strings or Group, which are always JSON encodable.
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (r Record) ValidateOrder(order []int) error {
	if len(order) != len(r.Groups) {
		return ErrInvalidOrder
	}
	valid := make(map[int]bool, len(r.Groups))
	for _, group := range r.Groups {
		valid[group.Priority] = true
	}
	for _, id := range order {
		if !valid[id] {
			return ErrInvalidOrder
		}
		delete(valid, id)
	}
	return nil
}

func (r Record) CheckState(state State) error {
	if state.Order == nil {
		return nil
	}
	if state.fingerprint != r.fingerprint {
		return ErrConfigChanged
	}
	return r.ValidateOrder(state.Order)
}

func (r Record) Apply(state State) (config.OriginConfig, error) {
	origin := r.Origin
	if state.Order == nil {
		return origin, nil
	}
	if err := r.CheckState(state); err != nil {
		return origin, err
	}
	// Reassign original priority values without changing any group members.
	ranks := make(map[int]int, len(state.Order))
	for i, id := range state.Order {
		ranks[id] = r.Groups[i].Priority
	}
	origin.ReturnToPriority = true
	origin.PriorityLevels = origin.EffectivePriorityLevels()
	for i := range origin.PriorityLevels {
		level := &origin.PriorityLevels[i]
		level.Priority = ranks[level.Priority]
	}
	origin.CNAMETargets = slices.Clone(origin.CNAMETargets)
	for i := range origin.CNAMETargets {
		target := &origin.CNAMETargets[i]
		target.Priority = ranks[target.Priority]
	}
	return origin, nil
}

func TargetKey(recordType, target string) string {
	if recordType == "CNAME" {
		return config.CanonicalDNSName(target)
	}
	if address, err := netip.ParseAddr(target); err == nil {
		return address.Unmap().String()
	}
	return target
}

func (r Record) HasTarget(target string) bool {
	key := TargetKey(r.Origin.RecordType, target)
	for _, group := range r.Groups {
		for _, candidate := range group.Targets {
			if key == TargetKey(r.Origin.RecordType, candidate) {
				return true
			}
		}
	}
	return false
}

func (s State) IsPaused(recordType, target string) bool {
	return slices.Contains(s.Paused, TargetKey(recordType, target))
}
