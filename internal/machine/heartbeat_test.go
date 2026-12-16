package machine_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/downloader"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/installer"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/machine"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/state"
)

// waitUntil은 cond가 참이 될 때까지 다운로드나 설치를 붙잡아 두는 콜백을
// 만든다. 정해진 시간 안에 참이 되지 않으면 테스트를 실패시킨다.
func waitUntil(t *testing.T, cond func() bool, msgAndArgs ...any) func() {
	return func() {
		assert.Eventually(t, cond, 2*time.Second, time.Millisecond, msgAndArgs...)
	}
}

// waitForCheckIns는 체크인이 atLeast번 오갈 때까지 기다리는 콜백을 만든다.
func waitForCheckIns(t *testing.T, ota *fakeOTA, atLeast int) func() {
	return waitUntil(t, func() bool { return ota.checkInCount() >= atLeast },
		"check-ins during update: want at least %d", atLeast)
}

// waitForCheckInStatus는 status를 담은 체크인이 올 때까지 기다리는 콜백을 만든다.
func waitForCheckInStatus(t *testing.T, ota *fakeOTA, status string) func() {
	return waitUntil(t, func() bool {
		for i := range ota.checkInCount() {
			if ota.checkInAt(i).Status == status {
				return true
			}
		}
		return false
	}, "check-in with status %s", status)
}

// 이슈 #82: 다운로드·설치 중에도 체크인한다. 업데이트 전 버전만 보내고
// lastUpdate는 보내지 않으며, 서버가 계속 대상이라고 응답해도 업데이트를 다시
// 시작하지 않는다. 업데이트가 끝나면 업데이트 중 체크인을 멈추고, 결과는 메인
// 루프의 체크인에서 보고한다.
func TestMachine_Run_ChecksInDuringUpdate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		respondCheckIn:    targetUntilUpdated,
		manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}
	updatedCheckIns := 0
	ota.onCheckIn = func(i int) {
		// 업데이트가 끝난 뒤에는 메인 루프만 체크인하므로 콜백이 겹치지 않는다.
		if ota.checkInAt(i).CurrentVersion == "1.1.0" {
			updatedCheckIns++
			if updatedCheckIns == 3 {
				cancel()
			}
		}
	}

	const checkInsBeforeInstallEnds = 4 // 메인 체크인 1번 + 업데이트 중 체크인 3번
	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
	inst := &fakeInstaller{
		results:   []installer.Result{{Path: "/data/firmware/current.bin"}},
		onInstall: waitForCheckIns(t, ota, checkInsBeforeInstallEnds),
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", checkInEveryMillisecond)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	assert.Equal(t, []int64{1}, ota.manifestCalls, "업데이트 중 받은 updateTarget으로 업데이트를 다시 시작하면 안 된다")
	assert.Equal(t, []int64{1}, dl.calls)

	calls := ota.checkInCalls
	firstUpdated := slices.IndexFunc(calls, func(call otaclient.CheckInRequest) bool {
		return call.CurrentVersion == "1.1.0"
	})
	require.GreaterOrEqual(t, firstUpdated, checkInsBeforeInstallEnds)

	assert.Nil(t, calls[0].LastUpdate)
	for i, call := range calls[1:firstUpdated] {
		assert.Equal(t, "1.0.0", call.CurrentVersion, "업데이트 중 체크인 %d", i)
		assert.Nil(t, call.LastUpdate, "업데이트 중 체크인 %d는 결과를 보내면 안 된다", i)
	}
	report := calls[firstUpdated].LastUpdate
	require.NotNil(t, report, "업데이트가 끝난 뒤 첫 메인 체크인이 결과를 보고해야 한다")
	assert.Equal(t, "SUCCEEDED", report.Result)
	for i, call := range calls[firstUpdated:] {
		assert.Equal(t, "1.1.0", call.CurrentVersion, "업데이트가 끝난 뒤 체크인 %d: 업데이트 중 체크인이 멈춰야 한다", i)
	}
}

// 이슈 #82: 재시작 후 INSTALLING을 이어서 설치하는 동안에도 체크인한다.
func TestMachine_Run_ChecksInWhileResumingInstall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}}}
	ota.onCheckIn = func(i int) {
		if ota.checkInAt(i).LastUpdate != nil {
			cancel()
		}
	}

	path, pending := writeResumableFirmware(t)
	inst := &fakeInstaller{
		results:   []installer.Result{{Path: "/data/firmware/current.bin"}},
		onInstall: waitForCheckIns(t, ota, 2),
	}
	store := &fakeStore{load: state.Snapshot{
		VehicleID:      "v1",
		Status:         state.StatusInstalling,
		CurrentVersion: "1.0.0",
		PendingUpdate:  pending,
	}}
	m := machine.New(ota, &fakeDownloader{path: path}, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", checkInEveryMillisecond)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, inst.calls, 1)
	calls := ota.checkInCalls
	require.GreaterOrEqual(t, len(calls), 3)
	for i, call := range calls[:2] {
		assert.Equal(t, "1.0.0", call.CurrentVersion, "설치 중 체크인 %d", i)
		assert.Nil(t, call.LastUpdate, "설치 중 체크인 %d", i)
		assert.Equal(t, "INSTALLING", call.Status, "설치 중 체크인 %d", i)
		assert.Equal(t, int64(1), call.CampaignID, "설치 중 체크인 %d", i)
	}
	last := calls[len(calls)-1]
	require.NotNil(t, last.LastUpdate)
	assert.Equal(t, "SUCCEEDED", last.LastUpdate.Result)
	assert.Equal(t, "IDLE", last.Status)
	assert.Zero(t, last.CampaignID)
}

// 이슈 #84: 체크인마다 마지막으로 저장한 업데이트 진행 상태를 보낸다. 메인
// 체크인은 IDLE을, 다운로드·설치 중 체크인은 그때의 상태와 캠페인을 보낸다.
func TestMachine_Run_ReportsUpdateProgressInCheckIns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		respondCheckIn:    targetUntilUpdated,
		manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}
	ota.onCheckIn = func(i int) {
		if ota.checkInAt(i).LastUpdate != nil {
			cancel()
		}
	}

	dl := &fakeDownloader{
		results:    []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}},
		onDownload: waitForCheckInStatus(t, ota, "DOWNLOADING"),
	}
	inst := &fakeInstaller{
		results:   []installer.Result{{Path: "/data/firmware/current.bin"}},
		onInstall: waitForCheckInStatus(t, ota, "INSTALLING"),
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", checkInEveryMillisecond)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	calls := ota.checkInCalls
	assert.Equal(t, "IDLE", calls[0].Status, "업데이트 전 메인 체크인")
	assert.Zero(t, calls[0].CampaignID, "업데이트 전 메인 체크인")
	for i, call := range calls {
		switch call.Status {
		case "DOWNLOADING", "INSTALLING":
			assert.Equal(t, int64(1), call.CampaignID, "체크인 %d (%s)", i, call.Status)
		case "IDLE":
			assert.Zero(t, call.CampaignID, "체크인 %d", i)
		default:
			assert.Fail(t, "알 수 없는 상태", "체크인 %d: %q", i, call.Status)
		}
	}
	last := calls[len(calls)-1]
	require.NotNil(t, last.LastUpdate, "업데이트가 끝난 뒤 메인 체크인이 결과를 보고해야 한다")
	assert.Equal(t, "IDLE", last.Status)
}

// 이슈 #84: 일시적 실패로 DOWNLOADING이 저장된 채 업데이트가 멈춰도, 업데이트
// 밖의 메인 체크인은 IDLE을 보낸다. 서버가 더 이상 대상이라고 응답하지 않으면
// 다시 업데이트하지 않으므로, 저장된 상태를 보내면 다운로드 중이 아닌 차량이
// 계속 DOWNLOADING으로 보인다.
func TestMachine_Run_MainCheckInReportsIdleAfterStalledUpdate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		manifestErrs:      []error{&otaclient.APIError{StatusCode: 500, Code: "INTERNAL_ERROR"}},
	}
	ota.onCheckIn = func(i int) {
		if i == 1 {
			cancel()
		}
	}
	store := &fakeStore{load: state.Snapshot{
		VehicleID:      "v1",
		Status:         state.StatusDownloading,
		CurrentVersion: "1.0.0",
		PendingUpdate:  &state.PendingUpdate{CampaignID: 1, TargetVersion: "1.1.0"},
	}}
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	require.Equal(t, []int64{1}, ota.manifestCalls, "재개한 업데이트가 매니페스트 조회에서 멈춰야 한다")
	for i, call := range ota.checkInCalls {
		assert.Equal(t, "IDLE", call.Status, "메인 체크인 %d", i)
		assert.Zero(t, call.CampaignID, "메인 체크인 %d", i)
	}
}

// 이슈 #82: 업데이트 중 체크인과 업데이트가 같은 토큰으로 401을 받으면 먼저 온
// 쪽만 다시 등록하고, 나중 쪽은 새 토큰으로 재시도한다.
func TestMachine_Run_UnauthorizedDuringUpdate_ReregistersOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	unauthorized := &otaclient.APIError{StatusCode: 401, Code: otaclient.CodeUnauthorized}
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}, {VehicleToken: "tok-2"}},
		respondCheckIn:    targetUntilUpdated,
		// 메인 체크인은 통과하고, 업데이트 중 첫 체크인이 401을 받는다.
		checkInErrs:       []error{nil, unauthorized, nil},
		manifestResponses: []otaclient.Manifest{{}, {CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}
	// 매니페스트 요청은 업데이트 중 체크인이 401을 받은 뒤에 옛 토큰으로 401을
	// 받는다. 그때는 이미 다시 등록했으므로 등록하지 않고 새 토큰으로 재시도한다.
	ota.manifestErrs = []error{unauthorized, nil}
	ota.onGetManifest = func(i int) {
		if i == 0 {
			waitForCheckIns(t, ota, 3)()
		}
	}
	ota.onCheckIn = func(i int) {
		if ota.checkInAt(i).LastUpdate != nil {
			cancel()
		}
	}

	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
	inst := &fakeInstaller{results: []installer.Result{{Path: "/data/firmware/current.bin"}}}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", checkInEveryMillisecond)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, ota.registerCalls, 2, "같은 토큰의 401로는 한 번만 다시 등록해야 한다")
	assert.Equal(t, "1.0.0", ota.registerCalls[1].CurrentVersion)
	assert.Equal(t, []string{"tok-1", "tok-2"}, ota.manifestTokens)
	assert.Equal(t, []string{"tok-1", "tok-1", "tok-2"}, ota.checkInTokens[:3])
	assert.Equal(t, []int64{1}, dl.calls)
}

// 이슈 #87: 업데이트 중 체크인도 첫 체크인, 성공 뒤, 실패 뒤 모두 기다릴
// 시간에 주입한 생성기로 jitter를 섞는다.
func TestMachine_Run_JittersWaitBetweenCheckInsDuringUpdate(t *testing.T) {
	tests := []struct {
		name        string
		checkInErrs []error
	}{
		{name: "성공 응답"},
		{name: "체크인 실패", checkInErrs: []error{nil, errBoom}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				respondCheckIn:    targetUntilUpdated,
				checkInErrs:       tt.checkInErrs,
				manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
			}
			const checkInsBeforeInstallEnds = 4 // 메인 체크인 1번 + 업데이트 중 체크인 3번
			ota.onCheckIn = func(i int) {
				if i >= checkInsBeforeInstallEnds {
					cancel()
				}
			}

			dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
			inst := &fakeInstaller{
				results:   []installer.Result{{Path: "/data/firmware/current.bin"}},
				onInstall: waitForCheckIns(t, ota, checkInsBeforeInstallEnds),
			}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key",
				machine.WithCheckInInterval(jitterTestInterval),
				machine.WithRandSource(fixedSource(math.MaxUint64)))

			err := runMachine(t, m, ctx, "1.0.0")
			require.ErrorIs(t, err, context.Canceled)

			require.GreaterOrEqual(t, len(ota.checkInTimes), checkInsBeforeInstallEnds)
			assertCheckInGapsAtLeast(t, ota.checkInTimes[:checkInsBeforeInstallEnds], longestJitteredWait)
		})
	}
}

// targetUntilUpdated는 서버처럼 응답한다. 차량이 1.1.0이 되기 전까지는
// 업데이트 중 체크인에도 캠페인 1을 계속 대상으로 응답한다.
func targetUntilUpdated(req otaclient.CheckInRequest) otaclient.CheckInResponse {
	if req.CurrentVersion == "1.1.0" {
		return otaclient.CheckInResponse{}
	}
	return otaclient.CheckInResponse{UpdateTarget: true, CampaignID: 1}
}

// writeResumableFirmware는 INSTALLING에서 재검증을 통과할 다운로드 파일과
// 그 파일의 PendingUpdate를 만든다.
func writeResumableFirmware(t *testing.T) (string, *state.PendingUpdate) {
	t.Helper()
	const firmware = "firmware"
	path := filepath.Join(t.TempDir(), "1.bin")
	require.NoError(t, os.WriteFile(path, []byte(firmware), 0o600))
	return path, &state.PendingUpdate{
		CampaignID:    1,
		TargetVersion: "1.1.0",
		Verification: &state.FirmwareVerification{
			Size:      int64(len(firmware)),
			SHA256:    fmt.Sprintf("%x", sha256.Sum256([]byte(firmware))),
			Signature: "signature",
			KeyID:     "v1",
		},
	}
}
