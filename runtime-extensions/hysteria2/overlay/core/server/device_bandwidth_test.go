package server

import (
	"net"
	"testing"
	"time"

	"github.com/proximavpn/proxima-vpn/pkg/devicebandwidth"
)

type bandwidthTestTCP struct{ net.Conn }

func (bandwidthTestTCP) Read(p []byte) (int, error)  { return len(p), nil }
func (bandwidthTestTCP) Write(p []byte) (int, error) { return len(p), nil }

type bandwidthTestUDP struct{ UDPConn }

func (bandwidthTestUDP) ReadFrom(p []byte) (int, string, error)  { return len(p), "target", nil }
func (bandwidthTestUDP) WriteTo(p []byte, _ string) (int, error) { return len(p), nil }

func TestDeviceBandwidthSharesTCPAndUDPByDirection(t *testing.T) {
	now := time.Now()
	limiter := devicebandwidth.NewLocalLimiter(func() time.Time { return now })
	limiter.SetRates(map[string]int{"metered": 1, "independent": 1})
	bandwidth := &DeviceBandwidth{limited: map[string]struct{}{"metered": {}, "independent": {}}, limiter: limiter}
	tcp := bandwidth.tcp(t.Context(), "metered", bandwidthTestTCP{})
	udp := bandwidth.udp(t.Context(), "metered", bandwidthTestUDP{})
	payload := make([]byte, 8192)
	if n, err := tcp.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("TCP upload = %d, %v", n, err)
	}
	if n, err := udp.WriteTo(payload, "target"); err != nil || n != len(payload) {
		t.Fatalf("UDP upload = %d, %v", n, err)
	}
	if n, err := tcp.Read(payload); err != nil || n != len(payload) {
		t.Fatalf("TCP download = %d, %v", n, err)
	}
	if n, _, err := udp.ReadFrom(payload); err != nil || n != len(payload) {
		t.Fatalf("UDP download = %d, %v", n, err)
	}
	remaining := int(devicebandwidth.BurstBytes(1)) - 2*len(payload)
	for _, direction := range []devicebandwidth.Direction{devicebandwidth.Upload, devicebandwidth.Download} {
		if p, err := limiter.Permit(t.Context(), "metered", direction, remaining); err != nil || !p.Allowed {
			t.Fatalf("%s remaining burst: %+v, %v", direction, p, err)
		}
		if p, err := limiter.Permit(t.Context(), "metered", direction, 1); err != nil || p.Allowed || p.RetryAfterMS == 0 {
			t.Fatalf("%s after both TCP and UDP used the burst: %+v, %v", direction, p, err)
		}
		if p, err := limiter.Permit(t.Context(), "independent", direction, devicebandwidth.MaxChunk); err != nil || !p.Allowed {
			t.Fatalf("independent device %s budget: %+v, %v", direction, p, err)
		}
	}
	unlimited := bandwidthTestTCP{}
	if bandwidth.tcp(t.Context(), "unlimited", unlimited) != unlimited {
		t.Fatal("unlimited device got a bandwidth wrapper")
	}
}
