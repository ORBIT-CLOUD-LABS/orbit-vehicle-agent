package machine

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestExponentialWait(t *testing.T) {
	const base = 10 * time.Second
	tests := []struct {
		failures int
		want     time.Duration
	}{
		{0, 0}, {1, base}, {2, 2 * base}, {3, 4 * base},
		{6, defaultRetryBackoffMax}, {math.MaxInt, defaultRetryBackoffMax},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, exponentialWait(base, defaultRetryBackoffMax, tt.failures), "failure count %d", tt.failures)
	}
	assert.Equal(t, time.Duration(math.MaxInt64), exponentialWait(math.MaxInt64/2+1, math.MaxInt64, 2))
}

func TestRetryDelay_JitterRespectsRetryAfterAndCap(t *testing.T) {
	const limit = 5 * time.Minute
	m := &Machine{retryBackoffMax: limit, rng: rand.New(rand.NewPCG(1, 2))}
	const floor = 4 * time.Minute
	first := m.retryDelay(30*time.Second, 7, floor)
	var varied bool
	for range 32 {
		wait := m.retryDelay(30*time.Second, 7, floor)
		assert.GreaterOrEqual(t, wait, floor)
		assert.LessOrEqual(t, wait, limit)
		varied = varied || wait != first
	}
	assert.True(t, varied)
}

func TestRetryDelay_BaseIntervalAboveConfiguredCap(t *testing.T) {
	const base = 10 * time.Minute
	m := &Machine{retryBackoffMax: 5 * time.Minute, rng: rand.New(rand.NewPCG(1, 2))}
	for _, failures := range []int{1, 3} {
		wait := m.retryDelay(base, failures, 0)
		assert.GreaterOrEqual(t, wait, 8*time.Minute)
		assert.LessOrEqual(t, wait, base)
	}
}

func TestRetryDelay_RetryAfterAtOrAboveCapUsesExactCap(t *testing.T) {
	const configuredCap = 5 * time.Minute
	m := &Machine{retryBackoffMax: configuredCap, rng: rand.New(rand.NewPCG(1, 2))}
	for _, base := range []time.Duration{30 * time.Second, 10 * time.Minute} {
		effectiveCap := max(base, configuredCap)
		for _, retryAfter := range []time.Duration{effectiveCap, time.Hour} {
			for range 4 {
				assert.Equal(t, effectiveCap, m.retryDelay(base, 1, retryAfter))
			}
		}
	}
}
