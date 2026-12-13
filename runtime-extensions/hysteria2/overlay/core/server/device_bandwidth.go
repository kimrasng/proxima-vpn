package server

import (
	"context"
	"net"

	"github.com/proximavpn/proxima-vpn/pkg/devicebandwidth"
)

// DeviceBandwidth shares an authenticated device's budgets between TCP and UDP
// on this Exit. The node agent supplies rates for its userpass configuration.
type DeviceBandwidth struct {
	limited map[string]struct{}
	limiter *devicebandwidth.LocalLimiter
}

func NewDeviceBandwidth(rates map[string]int) *DeviceBandwidth {
	limited := make(map[string]struct{}, len(rates))
	for id := range rates {
		limited[id] = struct{}{}
	}
	limiter := devicebandwidth.NewLocalLimiter(nil)
	limiter.SetRates(rates)
	return &DeviceBandwidth{limited: limited, limiter: limiter}
}

func (b *DeviceBandwidth) hasLimit(id string) bool {
	if b == nil {
		return false
	}
	_, ok := b.limited[id]
	return ok
}

type deviceTraffic struct {
	ctx     context.Context
	id      string
	limiter *devicebandwidth.LocalLimiter
}

func (b *DeviceBandwidth) tcp(ctx context.Context, id string, target net.Conn) net.Conn {
	if !b.hasLimit(id) {
		return target
	}
	return &limitedTCPConn{Conn: target, traffic: deviceTraffic{ctx, id, b.limiter}}
}

func (b *DeviceBandwidth) udp(ctx context.Context, id string, target UDPConn) UDPConn {
	if !b.hasLimit(id) {
		return target
	}
	return &limitedUDPConn{UDPConn: target, traffic: deviceTraffic{ctx, id, b.limiter}}
}

type limitedTCPConn struct {
	net.Conn
	traffic deviceTraffic
}

func (c *limitedTCPConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p[:min(len(p), devicebandwidth.MaxChunk)])
	if permitErr := c.traffic.limiter.Wait(c.traffic.ctx, c.traffic.id, devicebandwidth.Download, n); permitErr != nil {
		return 0, permitErr
	}
	return n, err
}

func (c *limitedTCPConn) Write(p []byte) (int, error) {
	if err := c.traffic.limiter.Wait(c.traffic.ctx, c.traffic.id, devicebandwidth.Upload, len(p)); err != nil {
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
	if permitErr := c.traffic.limiter.Wait(c.traffic.ctx, c.traffic.id, devicebandwidth.Download, n); permitErr != nil {
		return 0, addr, permitErr
	}
	return n, addr, err
}

func (c *limitedUDPConn) WriteTo(p []byte, addr string) (int, error) {
	if err := c.traffic.limiter.Wait(c.traffic.ctx, c.traffic.id, devicebandwidth.Upload, len(p)); err != nil {
		return 0, err
	}
	return c.UDPConn.WriteTo(p, addr)
}
