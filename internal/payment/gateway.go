// Package payment simulates a payment gateway: code validation with a
// configurable failure rate, and idempotent charges.
package payment

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"
)

// ErrDeclined is returned when the simulated gateway rejects a validation call.
var ErrDeclined = errors.New("payment code validation failed")

// Gateway is an in-memory payment gateway simulation. It is safe for concurrent use.
type Gateway struct {
	failureRate    float64
	alwaysFailCode string
	maxLatency     time.Duration

	mu      sync.Mutex
	rng     *rand.Rand
	charges map[string]string // idempotency key -> charge ID
	created int               // number of charges actually created
}

// NewGateway returns a gateway. seed makes the failure sequence reproducible in tests.
func NewGateway(failureRate float64, alwaysFailCode string, maxLatency time.Duration, seed uint64) *Gateway {
	return &Gateway{
		failureRate:    failureRate,
		alwaysFailCode: alwaysFailCode,
		maxLatency:     maxLatency,
		rng:            rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		charges:        map[string]string{},
	}
}

// Validate checks a payment code after a random delay up to the configured
// latency. It fails with probability failureRate, and always for alwaysFailCode.
func (g *Gateway) Validate(ctx context.Context, code string) error {
	g.mu.Lock()
	delay := time.Duration(0)
	if g.maxLatency > 0 {
		delay = time.Duration(g.rng.Int64N(int64(g.maxLatency)))
	}
	fail := g.rng.Float64() < g.failureRate
	g.mu.Unlock()

	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return ctx.Err()
	}
	if code == g.alwaysFailCode || fail {
		return ErrDeclined
	}
	return nil
}

// Charge charges an order at most once per idempotency key.
//
// The check and the insert happen under one lock, so concurrent calls with the
// same key (for example a timed-out attempt still running alongside its retry)
// create exactly one charge and all return the same charge ID.
//
// The record lives in process memory. A real provider stores idempotency keys
// durably; see the README for what that means for this simulation.
func (g *Gateway) Charge(_ context.Context, idempotencyKey string) (chargeID string, err error) {
	if idempotencyKey == "" {
		return "", errors.New("idempotency key is required")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if id, ok := g.charges[idempotencyKey]; ok {
		return id, nil
	}
	g.created++
	id := fmt.Sprintf("ch_%06d", g.created)
	g.charges[idempotencyKey] = id
	return id, nil
}

// ChargesCreated returns how many distinct charges were created. Used by tests.
func (g *Gateway) ChargesCreated() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.created
}
