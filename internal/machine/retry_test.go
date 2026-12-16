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
	assert.Equal(t, limit, m.retryDelay(30*time.Second, 1, time.Hour))
}
