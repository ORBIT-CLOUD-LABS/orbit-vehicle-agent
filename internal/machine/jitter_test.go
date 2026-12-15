package machine_test

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/machine"
)

// 이슈 #87: 대기 시간 d를 [d×0.8, d×1.2] 안에서 고른다.
func TestJitter_StaysWithinTwentyPercent(t *testing.T) {
	const d = 10 * time.Second

	assert.Equal(t, 8*time.Second, machine.Jitter(d, rand.New(fixedSource(0))), "가장 짧은 대기는 d×0.8")
	assert.Equal(t, 12*time.Second, machine.Jitter(d, rand.New(fixedSource(math.MaxUint64))), "가장 긴 대기는 d×1.2")
}

// 이슈 #87: d×1.2가 time.Duration 범위를 넘어도 음수가 되지 않고 가장 긴
// 대기 시간으로 끝난다. 음수가 되면 기다리지 않고 바로 체크인한다.
func TestJitter_ClampsOverflowToMaxDuration(t *testing.T) {
	const d = time.Duration(math.MaxInt64 / 10 * 9)

	assert.Equal(t, time.Duration(math.MaxInt64), machine.Jitter(d, rand.New(fixedSource(math.MaxUint64))))
}

// 이슈 #87: 평균 주기는 d 그대로 유지하면서 대기 시간을 범위 안에 고르게 흩는다.
func TestJitter_KeepsMeanAndSpreads(t *testing.T) {
	const (
		d       = 10 * time.Second
		samples = 10000
	)
	rng := rand.New(rand.NewPCG(1, 2))

	var sum time.Duration
	var below int
	for range samples {
		got := machine.Jitter(d, rng)
		require.GreaterOrEqual(t, got, 8*time.Second)
		require.LessOrEqual(t, got, 12*time.Second)
		sum += got
		if got < d {
			below++
		}
	}

	assert.InDelta(t, float64(d), float64(sum/samples), float64(d)/100, "평균은 d의 1% 안이어야 한다")
	assert.InDelta(t, samples/2, below, samples/20, "d보다 짧은 대기와 긴 대기가 반씩 나와야 한다")
}

// 이슈 #87: 주입한 생성기가 같으면 같은 대기 시간이 나온다.
func TestJitter_IsDeterministicWithSameSource(t *testing.T) {
	const d = 30 * time.Second
	a := rand.New(rand.NewPCG(7, 7))
	b := rand.New(rand.NewPCG(7, 7))

	for range 10 {
		assert.Equal(t, machine.Jitter(d, a), machine.Jitter(d, b))
	}
}
