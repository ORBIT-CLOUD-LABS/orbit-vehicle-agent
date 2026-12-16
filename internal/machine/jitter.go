package machine

import (
	"math"
	"math/rand/v2"
	"time"
)

// checkInJitter는 다음 체크인까지 기다릴 시간에 섞는 무작위 오차의 비율이다.
// 같은 순간에 체크인한 차량들이 이후에도 계속 같은 순간에 몰리지 않도록
// 대기 시간을 흩는다 (이슈 #87).
const checkInJitter = 0.2

// newRand는 WithRandSource를 주지 않았을 때 쓸, 무작위 시드로 만든 생성기를
// 반환한다. 차량마다 시드가 달라야 체크인 시각이 흩어진다.
func newRand() *rand.Rand {
	return rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
}

// WithRandSource는 체크인 대기 시간의 jitter에 쓸 무작위 값 생성기를 지정한다.
// 주지 않으면 무작위 시드로 만든 생성기를 쓴다. 테스트가 값을 고정할 때 쓴다.
func WithRandSource(src rand.Source) Option {
	return func(m *Machine) {
		m.rng = rand.New(src)
	}
}

// jitter는 d를 [d×(1-checkInJitter), d×(1+checkInJitter)] 안에서 균등하게 고른
// 값으로 바꾼다. 평균은 d와 같다. 범위를 넘으면 음수 대신 가장 긴
// time.Duration을 반환한다.
func jitter(d time.Duration, rng *rand.Rand) time.Duration {
	factor := 1 - checkInJitter + 2*checkInJitter*rng.Float64()
	jittered := float64(d) * factor
	if jittered >= math.MaxInt64 {
		return math.MaxInt64
	}
	return time.Duration(jittered)
}

// jittered는 m.rng로 d에 jitter를 적용한다. 메인 루프와 업데이트 중 체크인
// goroutine이 함께 부르므로 rngMu로 보호한다.
func (m *Machine) jittered(d time.Duration) time.Duration {
	m.rngMu.Lock()
	defer m.rngMu.Unlock()
	return jitter(d, m.rng)
}
