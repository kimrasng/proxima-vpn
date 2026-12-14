package server

import (
	"context"
	"net"

	"github.com/proximavpn/proxima-vpn/pkg/devicebandwidth"
)

// DeviceBandwidth shares an authenticated device's budgets between TCP and UDP
// on this Exit. The node agent supplies rates for its userpass configuration.
type DeviceBandwidth struct {
	limited map[string]deviceBandwidthQueues
	limiter *devicebandwidth.LocalLimiter
}

type deviceBandwidthQueues struct {
	upload   chan struct{}
	download chan struct{}
}

func NewDeviceBandwidth(rates map[string]int) *DeviceBandwidth {
	limited := make(map[string]deviceBandwidthQueues, len(rates))
	for id := range rates {
		limited[id] = deviceBandwidthQueues{upload: make(chan struct{}, 1), download: make(chan struct{}, 1)}
	}
	limiter := devicebandwidth.NewLocalLimiter(nil)
	limiter.SetRates(rates)
	return &DeviceBandwidth{limited: limited, limiter: limiter}
}

func (b *DeviceBandwidth) queuesFor(id string) deviceBandwidthQueues {
	if b == nil {
		return deviceBandwidthQueues{}
	}
	return b.limited[id]
}

type deviceTraffic struct {
	ctx     context.Context
	id      string
	limiter *devicebandwidth.LocalLimiter
	queues  deviceBandwidthQueues
}

// Hold the direction's queue position until the requested bytes are granted.
// Otherwise a stream waiting for a TCP chunk can lose every refill to smaller
// UDP datagrams, even though both flows use the same token bucket.
func (d deviceTraffic) wait(direction devicebandwidth.Direction, size int) error {
	if size <= 0 {
		return nil
	}
	queue := d.queues.upload
	if direction == devicebandwidth.Download {
		queue = d.queues.download
	}
	select {
	case queue <- struct{}{}:
		defer func() { <-queue }()
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
	return d.limiter.Wait(d.ctx, d.id, direction, size)
}

func (b *DeviceBandwidth) tcp(ctx context.Context, id string, target net.Conn) net.Conn {
	queues := b.queuesFor(id)
	if queues.upload == nil {
		return target
	}
	return &limitedTCPConn{Conn: target, traffic: deviceTraffic{ctx, id, b.limiter, queues}}
}

func (b *DeviceBandwidth) udp(ctx context.Context, id string, target UDPConn) UDPConn {
	queues := b.queuesFor(id)
	if queues.upload == nil {
		return target
	}
	return &limitedUDPConn{UDPConn: target, traffic: deviceTraffic{ctx, id, b.limiter, queues}}
}

type limitedTCPConn struct {
	net.Conn
	traffic deviceTraffic
}

func (c *limitedTCPConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p[:min(len(p), devicebandwidth.MaxChunk)])
	if permitErr := c.traffic.wait(devicebandwidth.Download, n); permitErr != nil {
		return 0, permitErr
	}
	return n, err
}

func (c *limitedTCPConn) Write(p []byte) (int, error) {
	if err := c.traffic.wait(devicebandwidth.Upload, len(p)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

type limitedUDPConn struct {
	UDPConn
	traffic deviceTraffic
}

func (c *limitedUDPConn) ReadFrom(p []byte) (int, string, error) {
	n, addr, err := c.UDPConn.ReadFrom(p)
	if permitErr := c.traffic.wait(devicebandwidth.Download, n); permitErr != nil {
		return 0, addr, permitErr
	}
	return n, addr, err
}

func (c *limitedUDPConn) WriteTo(p []byte, addr string) (int, error) {
	if err := c.traffic.wait(devicebandwidth.Upload, len(p)); err != nil {
		return 0, err
	}
	return c.UDPConn.WriteTo(p, addr)
}
