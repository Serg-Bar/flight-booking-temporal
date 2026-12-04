package payment

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChargeIsIdempotentUnderConcurrency(t *testing.T) {
	g := NewGateway(0, "00000", 0, 1)

	const callers = 50
	ids := make([]string, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := g.Charge(context.Background(), "order-1")
			assert.NoError(t, err)
			ids[i] = id
		}()
	}
	wg.Wait()

	assert.Equal(t, 1, g.ChargesCreated(), "concurrent charges with one key must create one charge")
	for _, id := range ids {
		assert.Equal(t, ids[0], id, "every caller must get the original charge ID")
	}

	// A different key is a different charge.
	other, err := g.Charge(context.Background(), "order-2")
	require.NoError(t, err)
	assert.NotEqual(t, ids[0], other)
	assert.Equal(t, 2, g.ChargesCreated())
}

func TestChargeRequiresKey(t *testing.T) {
	_, err := NewGateway(0, "", 0, 1).Charge(context.Background(), "")
	assert.Error(t, err)
}

func TestValidateFailureRate(t *testing.T) {
	g := NewGateway(0.15, "00000", 0, 42)
	const n = 20000
	failures := 0
	for range n {
		if g.Validate(context.Background(), "12345") != nil {
			failures++
		}
	}
	rate := float64(failures) / n
	assert.InDelta(t, 0.15, rate, 0.01, "observed failure rate %.3f", rate)
}

func TestValidateAlwaysFailCode(t *testing.T) {
	g := NewGateway(0, "00000", 0, 1)
	assert.ErrorIs(t, g.Validate(context.Background(), "00000"), ErrDeclined)
	assert.NoError(t, g.Validate(context.Background(), "12345"))
}
