package stats

import (
	"testing"

	"github.com/proximavpn/proxima-vpn/node-agent/internal/client"
	"github.com/proximavpn/proxima-vpn/node-agent/internal/process"
)

func TestCumulativeQueuesOnlyUnreportedBytes(t *testing.T) {
	dir := t.TempDir()
	collector := collectorForTest(t, dir, "http://localhost")
	totals := make(Cumulative)
	current := map[string]process.TrafficCounters{"device": {Upload: 100, Download: 50}}
	if err := totals.Record(collector, current); err != nil {
		t.Fatal(err)
	}
	if err := totals.Record(collector, current); err != nil {
		t.Fatal(err)
	}
	collector.outbox.bytes += maxOutboxBytes
	current["device"] = process.TrafficCounters{Upload: 125, Download: 80}
	if err := totals.Record(collector, current); err == nil {
		t.Fatal("accepted a sample without space to queue it")
	}
	collector.outbox.bytes -= maxOutboxBytes
	if err := totals.Record(collector, current); err != nil {
		t.Fatal(err)
	}

	// The published samples survive an agent restart. A fresh runtime also
	// starts its own counters from zero.
	collector = collectorForTest(t, dir, "http://localhost")
	newRuntime := make(Cumulative)
	if err := newRuntime.Record(collector, map[string]process.TrafficCounters{"device": {Upload: 3, Download: 7}}); err != nil {
		t.Fatal(err)
	}
	expected := []client.TrafficStat{
		{UUID: "device", Upload: 100, Download: 50},
		{UUID: "device", Upload: 25, Download: 30},
		{UUID: "device", Upload: 3, Download: 7},
	}
	if len(collector.outbox.files) != len(expected) {
		t.Fatalf("got %d batches, want %d", len(collector.outbox.files), len(expected))
	}
	for i, file := range collector.outbox.files {
		batch, err := collector.outbox.read(file)
		if err != nil || len(batch.Traffic) != 1 || batch.Traffic[0] != expected[i] {
			t.Fatalf("batch %d: %+v err=%v, want %+v", i, batch.Traffic, err, expected[i])
		}
	}
}
