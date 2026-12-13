package stats

import (
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/proximavpn/proxima-vpn/node-agent/internal/client"
	"github.com/proximavpn/proxima-vpn/node-agent/internal/process"
)

// Cumulative tracks a single runtime generation. Its caller samples before
// removing a peer or restarting the runtime and resets the matching baseline
// once the underlying counters are gone.
type Cumulative map[string]process.TrafficCounters

func (c Cumulative) Record(collector *Collector, current map[string]process.TrafficCounters) error {
	ids := slices.Sorted(maps.Keys(current))
	for batchIDs := range slices.Chunk(ids, 10000) {
		traffic := make([]client.TrafficStat, 0, len(batchIDs))
		for _, id := range batchIDs {
			previous, total := c[id], current[id]
			if total.Upload < previous.Upload || total.Download < previous.Download {
				return fmt.Errorf("cumulative traffic counter went backwards for %s", id)
			}
			up, down := total.Upload-previous.Upload, total.Download-previous.Download
			if up > math.MaxInt64 || down > math.MaxInt64-up {
				return fmt.Errorf("traffic counter overflow for %s", id)
			}
			if up != 0 || down != 0 {
				traffic = append(traffic, client.TrafficStat{UUID: id, Upload: int64(up), Download: int64(down)})
			}
		}
		if len(traffic) == 0 {
			continue
		}
		queued, err := collector.QueueTraffic(traffic)
		if queued {
			for _, sample := range traffic {
				c[sample.UUID] = current[sample.UUID]
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
