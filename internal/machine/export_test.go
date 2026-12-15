package machine

// Jitter는 체크인 대기 시간에 jitter를 적용하는 함수다. 범위와 평균을 직접
// 검증하는 테스트가 쓴다.
var Jitter = jitter

// WithoutCheckInsDuringUpdate는 업데이트 중 체크인을 끈다. 테스트 대역의
// 업데이트는 바로 끝나고 체크인 간격은 1ms라서, 업데이트 중 체크인이 끼어들면
// 체크인 순서를 정해 두고 검증하는 테스트가 흔들린다.
func WithoutCheckInsDuringUpdate() Option {
	return func(m *Machine) {
		m.skipCheckInsDuringUpdate = true
	}
}
