package devicebandwidth

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
)

// LocalLimiter shares one bucket per device and direction across all flows
// admitted by this runtime. Each Exit enforces its own plan rate.
type LocalLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	rates   map[string]int // device UUID -> Mbps; 0 = unlimited
	known   bool           // false until the first valid config generation
	buckets map[string]*tokenBucket
}

type tokenBucket struct {
	rate   float64 // bytes per second
	burst  float64
	tokens float64
	last   time.Time
}

func NewLocalLimiter(now func() time.Time) *LocalLimiter {
	if now == nil {
		now = time.Now
	}
	return &LocalLimiter{now: now, rates: map[string]int{}, buckets: map[string]*tokenBucket{}}
}

// SetRates replaces the per-device plan rates. Nil marks the rates unknown,
// which denies all metered traffic until a valid generation arrives.
func (l *LocalLimiter) SetRates(rates map[string]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rates == nil {
		l.rates, l.known = map[string]int{}, false
		l.buckets = map[string]*tokenBucket{}
		return
	}
	next := make(map[string]int, len(rates))
	for id, mbps := range rates {
		next[id] = max(mbps, 0)
	}
	// Drop buckets whose device left or whose rate changed, so a new limit
	// takes effect immediately instead of inheriting an old burst.
	for key, bucket := range l.buckets {
		id := key[:len(key)-2]
		mbps, ok := next[id]
		if !ok || bucketRate(mbps) != bucket.rate {
			delete(l.buckets, key)
		}
	}
	l.rates, l.known = next, true
}

func BytesPerSecond(mbps int) int64 { return int64(mbps) * 125000 }

func BurstBytes(mbps int) int64 {
	return max(MaxChunk, min(BytesPerSecond(mbps)/10, 262144))
}

func bucketRate(mbps int) float64 { return float64(BytesPerSecond(mbps)) }

// Permit returns a retry interval when the device has used its current budget.
func (l *LocalLimiter) Permit(ctx context.Context, uuid string, direction Direction, size int) (PermitResponse, error) {
	if err := ctx.Err(); err != nil {
		return PermitResponse{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	mbps, ok := l.rates[uuid]
	if !l.known || !ok {
		// Unknown device or no valid config: fail closed.
		return PermitResponse{DeniedReason: "device_not_authorized"}, nil
	}
	if mbps == 0 {
		return PermitResponse{Allowed: true}, nil
	}
	suffix := ":u"
	if direction == Download {
		suffix = ":d"
	}
	key := uuid + suffix
	now := l.now()
	bucket := l.buckets[key]
	if bucket == nil {
		rate := bucketRate(mbps)
		burst := float64(BurstBytes(mbps))
		bucket = &tokenBucket{rate: rate, burst: burst, tokens: burst, last: now}
		l.buckets[key] = bucket
	}
	if elapsed := now.Sub(bucket.last).Seconds(); elapsed > 0 {
		bucket.tokens = math.Min(bucket.burst, bucket.tokens+elapsed*bucket.rate)
		bucket.last = now
	}
	need := float64(size)
	if bucket.tokens >= need {
		bucket.tokens -= need
		return PermitResponse{Allowed: true}, nil
	}
	wait := int(math.Ceil((need - bucket.tokens) * 1000 / bucket.rate))
	return PermitResponse{RetryAfterMS: min(max(wait, 1), 1000)}, nil
}

// Wait obtains the budget for one write or datagram, including datagrams
// larger than the minimum burst. Callers keep packet boundaries intact.
func (l *LocalLimiter) Wait(ctx context.Context, id string, direction Direction, size int) error {
	for size > 0 {
		chunk := min(size, MaxChunk)
		permit, err := l.Permit(ctx, id, direction, chunk)
		if err != nil {
			return err
		}
		if permit.Allowed {
			size -= chunk
			continue
		}
		if permit.DeniedReason != "" {
			return errors.New(permit.DeniedReason)
		}
		timer := time.NewTimer(time.Duration(permit.RetryAfterMS) * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return nil
}
