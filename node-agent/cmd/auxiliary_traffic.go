package main

import (
	"context"
	"fmt"
	"log"

	"github.com/proximavpn/proxima-vpn/node-agent/internal/client"
	"github.com/proximavpn/proxima-vpn/node-agent/internal/process"
	"github.com/proximavpn/proxima-vpn/node-agent/internal/stats"
)

// The inbound loop owns the counter baselines and the runtime lifecycle. It
// can sample both immediately before config changes and on the stats interval.
type auxiliaryTraffic struct {
	collector           *stats.Collector
	wireGuardIdentities map[string]client.WireGuardPeer
	wireGuardTotals     stats.Cumulative
	wireGuardReady      bool
	wireGuardAdmitting  bool
	hysteriaSource      *process.Hysteria2TrafficStats
	hysteriaTotals      stats.Cumulative
	hysteriaUsers       map[string]bool // UUID to whether its plan meters traffic
	hysteriaReady       bool
	hysteriaAdmitting   bool
}

func (t *auxiliaryTraffic) resetWireGuard() {
	t.wireGuardIdentities = make(map[string]client.WireGuardPeer)
	t.wireGuardTotals = make(stats.Cumulative)
	t.wireGuardReady, t.wireGuardAdmitting = false, false
}

func (t *auxiliaryTraffic) resetHysteria(source *process.Hysteria2TrafficStats) {
	t.hysteriaSource = source
	t.hysteriaTotals = make(stats.Cumulative)
	t.hysteriaUsers = nil
	t.hysteriaReady, t.hysteriaAdmitting = false, false
}

func (t *auxiliaryTraffic) readiness() (wireGuard, hysteria bool) {
	return t.wireGuardReady && t.wireGuardAdmitting, t.hysteriaReady && t.hysteriaAdmitting
}

func (r *auxiliaryRuntimes) collectTraffic(ctx context.Context, report *auxiliaryReport) {
	r.sampleWireGuard(ctx)
	r.traffic.hysteriaReady = false
	if r.hysteria != nil && r.hysteria.IsRunning() && r.traffic.hysteriaSource != nil {
		if err := r.sampleHysteria(ctx); err != nil {
			log.Printf("collect Hysteria2 traffic: %v", err)
		} else {
			r.traffic.hysteriaReady = r.traffic.collector.HasCapacity()
		}
	}
	report.metering(r.traffic.readiness())
}

func (r *auxiliaryRuntimes) sampleWireGuard(ctx context.Context) {
	r.traffic.wireGuardReady = false
	if r.wireGuard == nil || !r.wireGuard.IsRunning() {
		return
	}
	if err := r.recordWireGuard(ctx); err != nil {
		log.Printf("collect WireGuard traffic: %v", err)
		return
	}
	r.traffic.wireGuardReady = r.traffic.collector.HasCapacity()
}

func (r *auxiliaryRuntimes) recordWireGuard(ctx context.Context) error {
	peers, err := r.wireGuard.PeerTraffic(ctx)
	if err != nil {
		return err
	}
	current := make(map[string]process.TrafficCounters, len(r.traffic.wireGuardIdentities))
	for key, peer := range r.traffic.wireGuardIdentities {
		if peer.UUID == "" {
			continue // The older API does not provide the accounting identity.
		}
		counters, ok := peers[key]
		if !ok {
			return fmt.Errorf("an applied WireGuard peer is missing from the transfer table")
		}
		if !peer.Metered {
			// Preserve the baseline if this same peer later moves to a capped plan.
			r.traffic.wireGuardTotals[peer.UUID] = counters
			continue
		}
		current[peer.UUID] = counters
	}
	return r.traffic.wireGuardTotals.Record(r.traffic.collector, current)
}

func (r *auxiliaryRuntimes) sampleHysteria(ctx context.Context) error {
	current, err := r.traffic.hysteriaSource.Snapshot(ctx)
	if err != nil {
		return err
	}
	devices := make(map[string]process.TrafficCounters, len(current))
	for id, metered := range r.traffic.hysteriaUsers {
		if counters, ok := current[id]; ok && metered {
			devices[id] = counters
		}
	}
	return r.traffic.hysteriaTotals.Record(r.traffic.collector, devices)
}
