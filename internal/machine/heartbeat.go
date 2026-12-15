package machine

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/state"
)

// updateProgress는 체크인마다 서버에 알리는 업데이트 진행 상태다. campaignID는
// 다운로드·설치 중일 때만 0이 아니다.
type updateProgress struct {
	status     state.Status
	campaignID int64
}

// currentProgress는 마지막으로 저장한 상태의 진행 상태를 반환한다. 어느
// goroutine에서든 부를 수 있다.
func (m *Machine) currentProgress() updateProgress {
	m.progressMu.Lock()
	defer m.progressMu.Unlock()
	return m.progress
}

// withCheckInsDuringUpdate는 update를 실행하는 동안 다른 goroutine에서 체크인을
// 이어 가고, update가 끝나면 그 goroutine을 멈춘 뒤 끝날 때까지 기다린다.
// 업데이트(매니페스트 조회·다운로드·검증·설치)가 길어져도 서버의
// last_seen_at과 위치가 갱신되게 한다. 첫 체크인은 firstWait 뒤에 한다.
//
// 업데이트 중 체크인은 업데이트를 시작할 때의 버전만 보낸다. 설치가 성공하기
// 전까지 버전은 바뀌지 않고, 업데이트 goroutine이 바꾸는 m.snap을 읽지 않기
// 위해서다.
func (m *Machine) withCheckInsDuringUpdate(ctx context.Context, firstWait time.Duration, update func(context.Context)) {
	if m.skipCheckInsDuringUpdate {
		update(ctx)
		return
	}
	currentVersion := m.snap.CurrentVersion

	checkInCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.checkInDuringUpdate(checkInCtx, currentVersion, firstWait)
	}()

	update(ctx)

	cancel()
	<-done
}

// checkInDuringUpdate는 ctx가 취소될 때까지 wait에 jitter를 섞은 간격마다
// 체크인한다. 결과는
// 업데이트가 끝난 뒤 메인 루프의 체크인에서 보고하므로 lastUpdate를 보내지
// 않는다. 서버는 결과를 받기 전까지 같은 캠페인을 계속 대상으로 응답하므로
// updateTarget은 무시하고 다음 간격만 쓴다. 진행 상태는 업데이트 goroutine이
// 마지막으로 저장한 상태를 보낸다.
func (m *Machine) checkInDuringUpdate(ctx context.Context, currentVersion string, wait time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.jittered(wait)):
		}

		resp, _, err := m.checkIn(ctx, currentVersion, nil, m.currentProgress())
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			m.logger.Warn("check-in during update failed, retrying next cycle", stepCheckIn.field(), zap.Error(err))
			wait = m.checkInInterval
			continue
		}
		wait = m.nextCheckIn(resp)
	}
}
