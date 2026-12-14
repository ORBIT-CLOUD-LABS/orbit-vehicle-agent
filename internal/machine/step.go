package machine

import (
	"go.uber.org/zap"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/state"
)

// step은 로그가 나온 OTA 흐름 단계다 (orbit docs/flow.md §3 차량 측 상태 흐름).
// 컨테이너 로그를 단계별로 거를 수 있게 로그의 step 필드로 남긴다.
type step string

const (
	stepRegister step = "register"
	stepCheckIn  step = "check_in"
	stepManifest step = "manifest"
	stepDownload step = "download"
	stepVerify   step = "verify"
	stepInstall  step = "install"
	stepReport   step = "report"
)

// field는 s를 step 로그 필드로 바꾼다. 단계를 정할 수 없는 빈 값이면 필드를
// 남기지 않는다.
func (s step) field() zap.Field {
	if s == "" {
		return zap.Skip()
	}
	return zap.String("step", string(s))
}

// stepOfResult는 업데이트 결과가 정해진 단계를 반환한다. flow.md §3에서
// 해시·서명·버전 확인은 검증 단계, 설치 성공·실패는 설치 단계다. 모르는 실패
// 사유는 단계를 짐작하지 않고 빈 값을 반환한다.
func stepOfResult(u *state.LastUpdate) step {
	switch u.FailureReason {
	case state.FailureDownloadFailed:
		return stepDownload
	case state.FailureHashMismatch, state.FailureSignatureInvalid, state.FailureDowngradeRejected:
		return stepVerify
	case "", state.FailureInstallFailed:
		return stepInstall
	default:
		return ""
	}
}
