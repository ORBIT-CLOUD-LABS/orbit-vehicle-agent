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

func TestRetryDelay_RetryAfterNearOrAboveCapSpreadsUpward(t *testing.T) {
	const configuredCap = 5 * time.Minute
	tests := []struct {
		name       string
		base       time.Duration
		retryAfter time.Duration
		min        time.Duration
		max        time.Duration
	}{
		{"상한 바로 아래", 30 * time.Second, 290 * time.Second, 290 * time.Second, 348 * time.Second},
		{"상한과 같음", 30 * time.Second, configuredCap, configuredCap, 6 * time.Minute},
		{"상한을 넘음", 30 * time.Second, time.Hour, configuredCap, 6 * time.Minute},
		{"기본 간격이 실효 상한", 10 * time.Minute, time.Hour, 10 * time.Minute, 12 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Machine{retryBackoffMax: configuredCap, rng: rand.New(rand.NewPCG(1, 2))}
			shortest, longest := time.Duration(math.MaxInt64), time.Duration(0)
			for range 1000 {
				wait := m.retryDelay(tt.base, 1, tt.retryAfter)
				shortest, longest = min(shortest, wait), max(longest, wait)
			}
			assert.GreaterOrEqual(t, shortest, tt.min)
			assert.LessOrEqual(t, longest, tt.max)
			assert.Greater(t, longest-shortest, (tt.max-tt.min)*9/10, "허용 범위에 고르게 흩어져야 한다")
		})
	}
}

func TestRetryDelay_ClampsOverflowToMaxDuration(t *testing.T) {
	m := &Machine{retryBackoffMax: math.MaxInt64, rng: rand.New(rand.NewPCG(1, 2))}
	assert.Equal(t, time.Duration(math.MaxInt64), m.retryDelay(30*time.Second, 1, math.MaxInt64))
}
