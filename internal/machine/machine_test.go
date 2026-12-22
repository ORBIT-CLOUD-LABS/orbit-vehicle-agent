package machine_test

import (
	"context"
	"errors"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/downloader"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/firmwaresignature"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/installer"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/location"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/machine"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/state"
)

var testIdentity = machine.VehicleIdentity{
	VehicleID: "v1",
	Model:     "model-x",
	HWVersion: "hw1",
	Region:    "kr",
	Factory:   "ulsan-1",
}

// checkInEveryMillisecond는 nextCheckInSeconds가 0인 응답으로 체크인을 연달아
// 일으키는 테스트가 기본 간격을 기다리지 않게 한다.
var checkInEveryMillisecond = machine.WithCheckInInterval(time.Millisecond)

// fastCheckIn은 checkInEveryMillisecond에 더해 업데이트 중 체크인을 끈다.
// 체크인 순서를 정해 두고 검증하는 테스트가 쓴다. 업데이트 중 체크인은
// heartbeat_test.go가 따로 검증한다.
func fastCheckIn(m *machine.Machine) {
	checkInEveryMillisecond(m)
	machine.WithoutCheckInsDuringUpdate()(m)
}

// runMachine은 m.Run을 goroutine에서 실행하고 반환될 때까지 기다린다. 넉넉한
// 시간 안에 끝나지 않으면 테스트를 실패시킨다. 테스트는 검증할 상황이 일어난
// 뒤 onCheckIn/onGetManifest 콜백에서 ctx를 취소하거나, 짧은 context
// 타임아웃으로 Run을 끝낸다.
func runMachine(t *testing.T, m *machine.Machine, ctx context.Context, initialVersion string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx, initialVersion) }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("machine.Run did not return in time")
		return nil
	}
}

// VEHICLE-REQ-002: 기동 시 등록해 토큰을 메모리에 보관한다.
// VEHICLE-REQ-001: 체크인 루프는 서버가 돌려준 nextCheckInSeconds를 반영한다.
func TestMachine_Run_RegistersThenLoopsCheckInsWithToken(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses: []otaclient.CheckInResponse{
			{UpdateTarget: false, NextCheckInSeconds: 0},
			{UpdateTarget: false, NextCheckInSeconds: 0},
		},
	}
	ota.onCheckIn = func(call int) {
		if call == 1 {
			cancel()
		}
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, ota.registerCalls, 1)
	assert.Equal(t, otaclient.RegisterRequest{
		VehicleID:      "v1",
		Model:          "model-x",
		HWVersion:      "hw1",
		Region:         "kr",
		Factory:        "ulsan-1",
		CurrentVersion: "1.0.0",
	}, ota.registerCalls[0])

	require.GreaterOrEqual(t, len(ota.checkInCalls), 2)
	for _, token := range ota.checkInTokens {
		assert.Equal(t, "tok-1", token)
	}
}

type testLocator func(time.Time) (location.Coordinates, bool)

func (locate testLocator) Locate(now time.Time) (location.Coordinates, bool) {
	return locate(now)
}

func TestMachine_Run_OmitsLocationWhenItBecomesUnavailable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}}}
	ota.onCheckIn = func(call int) {
		if call == 1 {
			cancel()
		}
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	locator := testLocator(func(now time.Time) (location.Coordinates, bool) {
		assert.False(t, now.IsZero())
		return location.Coordinates{Latitude: 37.5665, Longitude: 126.978}, len(ota.checkInCalls) == 0
	})
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn, machine.WithLocator(locator))

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, ota.checkInCalls, 2)
	assert.Equal(t, &otaclient.Location{Latitude: 37.5665, Longitude: 126.978}, ota.checkInCalls[0].Location)
	assert.Nil(t, ota.checkInCalls[1].Location)
}

// UPDATE-REQ-001: 체크인 200 OK 응답 후 보고했던 last_update를 지운다.
func TestMachine_Run_ClearsLastUpdateAfterSuccessfulCheckIn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: false, NextCheckInSeconds: 0}},
	}
	ota.onCheckIn = func(int) { cancel() }

	store := &fakeStore{load: state.Snapshot{
		VehicleID:      "v1",
		Status:         state.StatusIdle,
		CurrentVersion: "1.0.0",
		LastUpdate: &state.LastUpdate{
			CampaignID: 2,
			Result:     state.ResultSucceeded,
			FinishedAt: time.Now().Add(-time.Minute),
		},
	}}
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	saved, ok := store.lastSave()
	require.True(t, ok, "last_update를 지운 상태가 저장되어야 한다")
	assert.Nil(t, saved.LastUpdate)
	assert.Equal(t, state.StatusIdle, saved.Status)
	assert.Equal(t, "1.0.0", saved.CurrentVersion)
}

// 전체 성공 경로: MANIFEST-REQ-001, DOWNLOAD-REQ-001 →
// 매니페스트 → DOWNLOADING 저장 → 다운로드·검증 → INSTALLING 저장 → 설치 → 결과 저장 → IDLE.
func TestMachine_Run_SuccessfulUpdateFlow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
		manifestResponses: []otaclient.Manifest{{
			CampaignID:    1,
			TargetVersion: "1.1.0",
			FileSize:      10,
			SHA256:        "abc",
			DownloadURL:   "https://cdn.example/cmp-1",
		}},
	}
	ota.onCheckIn = func(int) { cancel() }

	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
	inst := &fakeInstaller{results: []installer.Result{{Path: "/data/firmware/current.bin"}}}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, store.saves, 3, "DOWNLOADING, INSTALLING, 결과(IDLE) 순으로 저장되어야 한다")
	assert.Equal(t, state.StatusDownloading, store.saves[0].Status)
	require.NotNil(t, store.saves[0].PendingUpdate)
	assert.Equal(t, int64(1), store.saves[0].PendingUpdate.CampaignID)
	assert.Equal(t, state.StatusInstalling, store.saves[1].Status)

	final := store.saves[2]
	assert.Equal(t, state.StatusIdle, final.Status)
	assert.Nil(t, final.PendingUpdate)
	assert.Equal(t, "1.1.0", final.CurrentVersion)
	require.NotNil(t, final.LastUpdate)
	assert.Equal(t, state.ResultSucceeded, final.LastUpdate.Result)
	assert.Equal(t, int64(1), final.LastUpdate.CampaignID)

	assert.Equal(t, []int64{1}, dl.calls)
	assert.Equal(t, []string{"/data/downloads/1.bin"}, inst.calls)
}

// 다운로드 파일 정리 (#70): 시작할 때 IDLE이면 한 번, 업데이트가 끝나 IDLE을
// 저장한 뒤 한 번 지운다. 다운로드 실패면 이어받도록 남긴다 (#99). 지우지 못해도
// 결과는 그대로 둔다.
func TestMachine_Run_ClearsDownloadsAfterSavingIdle(t *testing.T) {
	tests := []struct {
		name             string
		downloadErr      error
		installErr       error
		clearErr         error
		wantResult       state.Result
		wantClearedAfter []int // Clear를 호출했을 때까지 저장된 스냅샷 수
	}{
		{name: "설치 성공", wantResult: state.ResultSucceeded, wantClearedAfter: []int{0, 3}},
		{name: "설치 실패", installErr: &installer.Error{Reason: installer.FailureInstallFailed, Err: errBoom}, wantResult: state.ResultFailed, wantClearedAfter: []int{0, 3}},
		{name: "다운로드 실패는 이어받도록 남김", downloadErr: &downloader.Error{Reason: downloader.FailureDownloadFailed, Err: errBoom}, wantResult: state.ResultFailed, wantClearedAfter: []int{0}},
		{name: "해시 불일치", downloadErr: &downloader.Error{Reason: downloader.FailureHashMismatch, Err: errBoom}, wantResult: state.ResultFailed, wantClearedAfter: []int{0, 2}},
		{name: "정리 실패는 경고만 남김", clearErr: errBoom, wantResult: state.ResultSucceeded, wantClearedAfter: []int{0, 3}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
				manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
			}
			ota.onCheckIn = func(int) { cancel() }

			dl := &fakeDownloader{
				results:  []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}},
				errs:     []error{tt.downloadErr},
				clearErr: tt.clearErr,
			}
			inst := &fakeInstaller{errs: []error{tt.installErr}}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			var clearedAfter []int
			dl.onClear = func() { clearedAfter = append(clearedAfter, len(store.saves)) }
			core, logs := observer.New(zap.WarnLevel)
			m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key", fastCheckIn)

			err := runMachine(t, m, ctx, "1.0.0")
			require.ErrorIs(t, err, context.Canceled)

			assert.Equal(t, tt.wantClearedAfter, clearedAfter)
			wantWarns := 0
			if tt.clearErr != nil {
				wantWarns = len(tt.wantClearedAfter) // 정리할 때마다 경고 한 줄
			}
			assert.Equal(t, wantWarns, logs.FilterMessage("remove downloaded firmware failed").Len())
			final, ok := store.lastSave()
			require.True(t, ok)
			assert.Equal(t, state.StatusIdle, final.Status)
			require.NotNil(t, final.LastUpdate)
			assert.Equal(t, tt.wantResult, final.LastUpdate.Result)
		})
	}
}

// 다운로드 파일 정리 (#70): IDLE 저장에 실패하면 INSTALLING에서 재개할 수
// 있게 다운로드 파일을 지우지 않는다.
func TestMachine_Run_IdleSaveFailure_KeepsDownloads(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
		manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}
	ota.onCheckIn = func(int) { cancel() }

	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
	store := &fakeStore{
		load:     state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"},
		failSave: func(snap state.Snapshot) bool { return snap.Status == state.StatusIdle },
	}
	m := machine.New(ota, dl, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	assert.Equal(t, 1, dl.clearCalls, "시작할 때 한 번만 지우고, 저장에 실패한 결과 뒤에는 지우지 않아야 한다")
	final, ok := store.lastSave()
	require.True(t, ok)
	assert.Equal(t, state.StatusInstalling, final.Status, "저장에 실패하면 재개할 수 있게 INSTALLING에 남아야 한다")
}

// DOWNLOAD-REQ-001: 다운로드 실패는 DOWNLOAD_FAILED로 저장하고 IDLE로 돌아간다.
func TestMachine_Run_DownloadFailure_RecordsDownloadFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
		manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}
	ota.onCheckIn = func(int) { cancel() }

	dl := &fakeDownloader{errs: []error{&downloader.Error{Reason: downloader.FailureDownloadFailed, Err: errBoom}}}
	inst := &fakeInstaller{}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	final, ok := store.lastSave()
	require.True(t, ok)
	assert.Equal(t, state.StatusIdle, final.Status)
	assert.Equal(t, "1.0.0", final.CurrentVersion, "실패했으므로 버전은 바뀌지 않아야 한다")
	require.NotNil(t, final.LastUpdate)
	assert.Equal(t, state.ResultFailed, final.LastUpdate.Result)
	assert.Equal(t, state.FailureDownloadFailed, final.LastUpdate.FailureReason)
	assert.Empty(t, inst.calls, "다운로드에 실패하면 설치를 시도하지 않아야 한다")
}

// DOWNLOAD-REQ-001: SHA-256 불일치는 HASH_MISMATCH로 저장한다.
func TestMachine_Run_HashMismatch_RecordsHashMismatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
		manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}
	ota.onCheckIn = func(int) { cancel() }

	dl := &fakeDownloader{errs: []error{&downloader.Error{Reason: downloader.FailureHashMismatch, Err: errBoom}}}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	final, ok := store.lastSave()
	require.True(t, ok)
	require.NotNil(t, final.LastUpdate)
	assert.Equal(t, state.FailureHashMismatch, final.LastUpdate.FailureReason)
}

// 설치 §⑦ (docs/flow.md, 전용 REQ-ID 없음): 설치 실패는 INSTALL_FAILED로 저장한다.
func TestMachine_Run_InstallFailure_RecordsInstallFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
		manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}
	ota.onCheckIn = func(int) { cancel() }

	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
	inst := &fakeInstaller{errs: []error{&installer.Error{Reason: installer.FailureInstallFailed, Err: errBoom}}}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	final, ok := store.lastSave()
	require.True(t, ok)
	assert.Equal(t, "1.0.0", final.CurrentVersion)
	require.NotNil(t, final.LastUpdate)
	assert.Equal(t, state.FailureInstallFailed, final.LastUpdate.FailureReason)
}

// #79: 설치 중 종료 신호로 ctx가 취소되면 설치 실패로 기록하지 않고 INSTALLING을
// 남긴다. 다시 켜면 INSTALLING에서 재검증한 뒤 설치를 이어 간다.
func TestMachine_Run_InstallCanceled_LeavesInstalling(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
		manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}

	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
	inst := &fakeInstaller{
		errs:      []error{context.Canceled},
		onInstall: cancel,
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, inst.calls, 1)
	final, ok := store.lastSave()
	require.True(t, ok)
	assert.Equal(t, state.StatusInstalling, final.Status)
	assert.Equal(t, "1.0.0", final.CurrentVersion)
	assert.NotNil(t, final.PendingUpdate)
	assert.Nil(t, final.LastUpdate, "취소된 설치를 실패 결과로 남기면 안 된다")
}

// MANIFEST-REQ-001: 매니페스트 404/409/410과 일시 중지(409 CAMPAIGN_PAUSED)는
// 실패 결과 없이 IDLE로 돌아간다.
func TestMachine_Run_ManifestNotTarget_GoesIdleWithoutFailureResult(t *testing.T) {
	tests := []struct {
		name string
		code string
	}{
		{"campaign not found", otaclient.CodeCampaignNotFound},
		{"not update target", otaclient.CodeNotUpdateTarget},
		{"campaign inactive", otaclient.CodeCampaignInactive},
		{"campaign paused", otaclient.CodeCampaignPaused},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
				manifestErrs:      []error{&otaclient.APIError{StatusCode: 409, Code: tt.code}},
			}
			ota.onCheckIn = func(int) { cancel() }

			dl := &fakeDownloader{}
			inst := &fakeInstaller{}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

			err := runMachine(t, m, ctx, "1.0.0")
			require.ErrorIs(t, err, context.Canceled)

			require.Len(t, store.saves, 1)
			assert.Equal(t, state.StatusIdle, store.saves[0].Status)
			assert.Nil(t, store.saves[0].PendingUpdate)
			assert.Nil(t, store.saves[0].LastUpdate, "대상이 아닌 경우 실패 결과를 남기지 않아야 한다")
			assert.Empty(t, dl.calls)
			assert.Empty(t, inst.calls)
		})
	}
}

// 재시도 정책(이슈 #12): 매니페스트 조회 자체가 (404/409/410이 아닌 사유로) 실패하면
// 상태를 바꾸지 않고 다음 체크인 주기에 다시 시도한다.
func TestMachine_Run_ManifestTransientError_LeavesStateUnchangedForNextCycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
		manifestErrs:      []error{errBoom},
	}
	ota.onCheckIn = func(int) { cancel() }

	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	assert.Empty(t, store.saves, "일시적인 매니페스트 조회 실패는 상태를 저장하지 않아야 한다")
}

// DOWNLOAD-REQ-001: CDN이 서명 URL을 거부(403/410)하면 매니페스트를 다시 요청해 재다운로드한다.
func TestMachine_Run_CDNRejectsURL_RefetchesManifestAndRetriesDownload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
		manifestResponses: []otaclient.Manifest{
			{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/old"},
			{CampaignID: 1, TargetVersion: "1.2.0", FileSize: 12, SHA256: "ABC", DownloadURL: "https://cdn.example/new", KeyID: "v2", Signature: "fresh-signature"},
		},
	}
	ota.onCheckIn = func(int) { cancel() }

	dl := &fakeDownloader{
		errs:    []error{downloader.ErrManifestExpired, nil},
		results: []downloader.Result{{}, {Path: "/data/downloads/1.bin", Size: 12, SHA256: "abc"}},
	}
	inst := &fakeInstaller{results: []installer.Result{{Path: "/data/firmware/current.bin"}}}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	verifier := &fakeSignatureVerifier{}
	m := machine.New(ota, dl, inst, store, verifier, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, ota.manifestCalls, 2)
	require.Len(t, dl.calls, 2)
	assert.Equal(t, []signatureCall{{
		keyID: "v2", signature: "fresh-signature",
		metadata: firmwaresignature.Metadata{Model: testIdentity.Model, Version: "1.2.0", SHA256: "abc", Size: 12},
	}}, verifier.calls)
	require.Len(t, store.saves, 3)
	require.NotNil(t, store.saves[1].PendingUpdate)
	assert.Equal(t, &state.FirmwareVerification{Size: 12, SHA256: "abc", Signature: "fresh-signature", KeyID: "v2"}, store.saves[1].PendingUpdate.Verification)

	final, ok := store.lastSave()
	require.True(t, ok)
	assert.Equal(t, state.StatusIdle, final.Status)
	require.NotNil(t, final.LastUpdate)
	assert.Equal(t, state.ResultSucceeded, final.LastUpdate.Result)
	assert.Equal(t, "1.2.0", final.CurrentVersion)
}

// 재시작 복구: DOWNLOADING 상태였으면 매니페스트를 다시 요청해 다운로드를 재개한다.
func TestMachine_Run_RestartRecovery_Downloading_RefetchesManifest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: false, NextCheckInSeconds: 0}},
		manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}
	ota.onCheckIn = func(int) { cancel() }

	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
	inst := &fakeInstaller{results: []installer.Result{{Path: "/data/firmware/current.bin"}}}
	store := &fakeStore{load: state.Snapshot{
		VehicleID:      "v1",
		Status:         state.StatusDownloading,
		CurrentVersion: "1.0.0",
		PendingUpdate:  &state.PendingUpdate{CampaignID: 1, TargetVersion: "1.1.0"},
	}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	assert.Equal(t, "1.0.0", ota.registerCalls[0].CurrentVersion, "등록은 복구 전 버전으로 수행되어야 한다")
	require.Len(t, ota.manifestCalls, 1)
	require.Len(t, dl.calls, 1)
	require.Len(t, inst.calls, 1)

	require.GreaterOrEqual(t, len(ota.checkInCalls), 1)
	lastUpdate := ota.checkInCalls[0].LastUpdate
	require.NotNil(t, lastUpdate, "복구된 결과는 다음 체크인에 보고되어야 한다")
	assert.Equal(t, "SUCCEEDED", lastUpdate.Result)
	assert.Equal(t, int64(1), lastUpdate.CampaignID)
}

// VEHICLE-REQ-001: 체크인이 401이면 재등록 후 재개한다.
func TestMachine_Run_CheckInUnauthorized_ReregistersAndRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}, {VehicleToken: "tok-2"}},
		checkInErrs:       []error{&otaclient.APIError{StatusCode: 401, Code: otaclient.CodeUnauthorized}, nil},
		checkInResponses:  []otaclient.CheckInResponse{{}, {UpdateTarget: false, NextCheckInSeconds: 0}},
	}
	ota.onCheckIn = func(call int) {
		if call == 1 {
			cancel()
		}
	}

	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, ota.registerCalls, 2, "최초 등록 + 401 이후 재등록")
	assert.Equal(t, "ulsan-1", ota.registerCalls[1].Factory, "재등록에도 생산 공장을 보내야 한다")
	require.Len(t, ota.checkInTokens, 2)
	assert.Equal(t, "tok-1", ota.checkInTokens[0])
	assert.Equal(t, "tok-2", ota.checkInTokens[1])
}

// MANIFEST-REQ-001: 매니페스트 조회가 401이면 재등록 후 재개한다.
func TestMachine_Run_GetManifestUnauthorized_ReregistersAndRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}, {VehicleToken: "tok-2"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0}},
		manifestErrs:      []error{&otaclient.APIError{StatusCode: 401, Code: otaclient.CodeUnauthorized}, nil},
		manifestResponses: []otaclient.Manifest{{}, {CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc", DownloadURL: "https://cdn.example/cmp-1"}},
	}
	ota.onGetManifest = func(call int) {
		if call == 1 {
			cancel()
		}
	}

	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
	inst := &fakeInstaller{results: []installer.Result{{Path: "/data/firmware/current.bin"}}}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, ota.registerCalls, 2)
	require.Len(t, ota.manifestTokens, 2)
	assert.Equal(t, "tok-1", ota.manifestTokens[0])
	assert.Equal(t, "tok-2", ota.manifestTokens[1])

	final, ok := store.lastSave()
	require.True(t, ok)
	require.NotNil(t, final.LastUpdate)
	assert.Equal(t, state.ResultSucceeded, final.LastUpdate.Result)
}

// flow.md ③: 등록 키나 요청이 거부되면 재시도 없이 시작 실패로 끝난다.
func TestMachine_Run_InitialRegistrationFailure_ReturnsErrorWithoutRetry(t *testing.T) {
	tests := []struct {
		name   string
		apiErr *otaclient.APIError
	}{
		{"잘못된 등록 키", &otaclient.APIError{StatusCode: http.StatusUnauthorized, Code: otaclient.CodeInvalidEnrollmentKey}},
		{"접근 거부", &otaclient.APIError{StatusCode: http.StatusForbidden}},
		{"잘못된 요청", &otaclient.APIError{StatusCode: http.StatusBadRequest}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ota := &fakeOTA{registerErrs: []error{tt.apiErr}}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "wrong-key")
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			err := runMachine(t, m, ctx, "1.0.0")

			require.ErrorIs(t, err, tt.apiErr)
			assert.Len(t, ota.registerCalls, 1)
			assert.Empty(t, ota.checkInCalls)
		})
	}
}

// 재시도 정책(이슈 #12): 체크인 자체가 실패하면 실패 사유를 저장하지 않고
// 다음 체크인 주기(기본 간격)까지 기다렸다가 재시도한다.
func TestMachine_Run_CheckInFailure_WaitsDefaultIntervalBeforeRetry(t *testing.T) {
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInErrs:       []error{errBoom},
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key")

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	assert.Len(t, ota.checkInCalls, 1, "기본 재시도 간격이 짧은 테스트 타임아웃보다 길어 다시 호출되지 않아야 한다")
	assert.Empty(t, store.saves, "체크인 실패는 실패 사유를 저장하지 않는다")
}

// VEHICLE-REQ-001: 서버가 nextCheckInSeconds를 0 이하로 주면 쉬지 않고
// 체크인하지 않도록 기본 간격을 기다린다.
func TestMachine_Run_NonPositiveNextCheckIn_WaitsDefaultInterval(t *testing.T) {
	tests := []struct {
		name    string
		seconds int
	}{
		{name: "0", seconds: 0},
		{name: "음수", seconds: -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: false, NextCheckInSeconds: tt.seconds}},
			}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key")

			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()

			err := runMachine(t, m, ctx, "1.0.0")
			require.ErrorIs(t, err, context.DeadlineExceeded)

			assert.Len(t, ota.checkInCalls, 1, "기본 간격이 짧은 테스트 타임아웃보다 길어 다시 호출되지 않아야 한다")
		})
	}
}

// VEHICLE-REQ-001: WithCheckInInterval로 준 간격을 기본 간격 대신 쓴다.
func TestMachine_Run_WithCheckInInterval_OverridesDefaultInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: false, NextCheckInSeconds: 0}},
	}
	ota.onCheckIn = func(call int) {
		if call == 1 {
			cancel()
		}
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key",
		machine.WithCheckInInterval(time.Millisecond))

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)
	assert.Len(t, ota.checkInCalls, 2)
}

// jitterTestInterval은 jitter 적용을 검증하는 테스트의 체크인 간격이다.
// longestJitteredWait은 생성기를 fixedSource(math.MaxUint64)로 고정했을 때의
// 대기 시간이다. jitter 없이 기다리면 체크인 사이 간격이 이보다 짧다.
const (
	jitterTestInterval  = 50 * time.Millisecond
	longestJitteredWait = jitterTestInterval * 6 / 5
)

// assertCheckInGapsAtLeast는 times의 연이은 체크인 사이 간격이 모두 atLeast
// 이상인지 확인한다. 타이머는 정한 시간보다 일찍 끝나지 않으므로 아래쪽
// 경계만 검사한다.
func assertCheckInGapsAtLeast(t *testing.T, times []time.Time, atLeast time.Duration) {
	t.Helper()
	for i := 1; i < len(times); i++ {
		assert.GreaterOrEqual(t, times[i].Sub(times[i-1]), atLeast, "체크인 %d와 %d 사이 간격", i-1, i)
	}
}

// 이슈 #87: 메인 루프는 체크인이 성공하든 실패하든 다음 체크인까지 기다릴
// 시간에 주입한 생성기로 jitter를 섞는다.
func TestMachine_Run_JittersWaitBeforeNextCheckIn(t *testing.T) {
	tests := []struct {
		name        string
		checkInErrs []error
	}{
		{name: "성공 응답"},
		{name: "체크인 실패", checkInErrs: []error{errBoom}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInErrs:       tt.checkInErrs,
			}
			ota.onCheckIn = func(call int) {
				if call == 2 {
					cancel()
				}
			}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.NewNop(), testIdentity, "enroll-key",
				machine.WithCheckInInterval(jitterTestInterval),
				machine.WithRandSource(fixedSource(math.MaxUint64)))

			err := runMachine(t, m, ctx, "1.0.0")
			require.ErrorIs(t, err, context.Canceled)

			require.Len(t, ota.checkInTimes, 3)
			assertCheckInGapsAtLeast(t, ota.checkInTimes, longestJitteredWait)
		})
	}
}

// 부하 시험에서 차량 흐름을 로그로 따라갈 수 있게, 업데이트 한 번의 등록부터
// 결과 보고까지를 단계별 Info 로그로 남긴다.
func TestMachine_Run_LogsUpdateFlow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses: []otaclient.CheckInResponse{
			{UpdateTarget: true, CampaignID: 1, NextCheckInSeconds: 0},
			{UpdateTarget: false, NextCheckInSeconds: 0},
		},
		manifestResponses: []otaclient.Manifest{{
			CampaignID:    1,
			TargetVersion: "1.1.0",
			FileSize:      10,
			SHA256:        "abc",
			Edge:          &otaclient.ManifestEdge{EdgeID: "edge-seoul"},
			DownloadURL:   "https://cdn.example/cmp-1",
			FallbackURLs:  []otaclient.FallbackURL{{EdgeID: "edge-daejeon", URL: "https://cdn-daejeon.example/cmp-1"}},
			KeyID:         "v1",
		}},
	}
	ota.onCheckIn = func(n int) {
		if n == 1 {
			cancel()
		}
	}

	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin", Size: 10}}}
	inst := &fakeInstaller{results: []installer.Result{{Path: "/data/firmware/current.bin"}}}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	core, logs := observer.New(zap.InfoLevel)
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key", fastCheckIn)

	err := runMachine(t, m, ctx, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)

	type entry struct {
		msg    string
		fields map[string]any
	}
	type flow struct{ msg, step string }
	var got []entry
	var flows []flow
	for _, e := range logs.All() {
		fields := e.ContextMap()
		got = append(got, entry{msg: e.Message, fields: fields})
		step, _ := fields["step"].(string)
		flows = append(flows, flow{msg: e.Message, step: step})
	}
	require.Equal(t, []flow{
		{"vehicle registered", "register"},
		{"manifest received", "manifest"},
		{"state changed", "download"},
		{"download completed", "download"},
		{"firmware signature verified", "verify"},
		{"state changed", "install"},
		{"state changed", "install"},
		{"update finished", "install"},
		{"update result reported", "report"},
	}, flows)

	manifest := got[1].fields
	assert.Equal(t, int64(1), manifest["campaignId"])
	assert.Equal(t, "1.1.0", manifest["targetVersion"])
	assert.Equal(t, "edge-seoul", manifest["edgeId"])
	assert.Equal(t, int64(1), manifest["fallbackEdgeCount"])
	assert.Equal(t, "IDLE", got[2].fields["from"])
	assert.Equal(t, "DOWNLOADING", got[2].fields["to"])
	assert.Equal(t, "edge-seoul", got[3].fields["edgeId"])
	assert.Equal(t, int64(10), got[3].fields["fileSize"])
	assert.Contains(t, got[3].fields, "duration")
	assert.Equal(t, "v1", got[4].fields["keyId"])
	assert.Equal(t, "INSTALLING", got[5].fields["to"])
	assert.Equal(t, "IDLE", got[6].fields["to"])
	assert.Equal(t, "1.1.0", got[6].fields["currentVersion"])
	assert.Equal(t, "SUCCEEDED", got[7].fields["result"])
	assert.Equal(t, int64(1), got[8].fields["campaignId"])

	// 호출 순서: 등록, 체크인, 매니페스트, 결과를 보고한 체크인.
	// 서버 로그와 이을 수 있도록 실제로 보낸 요청 ID를 로그에 남긴다.
	require.Len(t, ota.requestIDs, 4)
	assert.Equal(t, ota.requestIDs[0], got[0].fields["requestId"])
	assert.Equal(t, ota.requestIDs[2], got[1].fields["requestId"])
	assert.Equal(t, ota.requestIDs[3], got[8].fields["requestId"])
}

// 업데이트 결과 로그에는 결과가 정해진 단계를 남긴다 (flow.md §3: 해시·서명·버전
// 확인은 검증, 설치 성공·실패는 설치).
func TestMachine_Run_LogsStepOfUpdateResult(t *testing.T) {
	tests := []struct {
		name        string
		target      string
		downloadErr error
		verifyErr   error
		installErr  error
		wantStep    string
	}{
		{name: "다운로드 실패", target: "1.1.0", downloadErr: errors.New("connection refused"), wantStep: "download"},
		{name: "해시 불일치", target: "1.1.0", downloadErr: &downloader.Error{Reason: downloader.FailureHashMismatch, Err: errors.New("sha256 mismatch")}, wantStep: "verify"},
		{name: "서명 불일치", target: "1.1.0", verifyErr: errors.New("bad signature"), wantStep: "verify"},
		{name: "다운그레이드 거부", target: "0.9.0", wantStep: "verify"},
		{name: "설치 실패", target: "1.1.0", installErr: errors.New("disk full"), wantStep: "install"},
		{name: "성공", target: "1.1.0", wantStep: "install"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}, {}},
				manifestResponses: []otaclient.Manifest{{CampaignID: 1, TargetVersion: tt.target, DownloadURL: "https://cdn.example/cmp-1"}},
			}
			ota.onCheckIn = func(n int) {
				if n == 1 {
					cancel()
				}
			}
			dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin"}}, errs: []error{tt.downloadErr}}
			inst := &fakeInstaller{errs: []error{tt.installErr}}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			core, logs := observer.New(zap.InfoLevel)
			m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{err: tt.verifyErr}, zap.New(core), testIdentity, "enroll-key", fastCheckIn)

			require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

			finished := logs.FilterMessage("update finished").All()
			require.Len(t, finished, 1)
			assert.Equal(t, tt.wantStep, finished[0].ContextMap()["step"])

			toIdle := logs.FilterMessage("state changed").FilterField(zap.String("to", string(state.StatusIdle))).All()
			require.Len(t, toIdle, 1)
			assert.Equal(t, tt.wantStep, toIdle[0].ContextMap()["step"])
		})
	}
}

// 다음 주기에 재시도하는 실패 로그에도 실패한 단계를 남기고, 서버 로그에서 그
// 요청을 찾을 수 있게 에러에 요청 ID를 붙인다.
func TestMachine_Run_LogsStepOfRetriedFailure(t *testing.T) {
	serverErr := &otaclient.APIError{StatusCode: 500}
	tests := []struct {
		name        string
		ota         *fakeOTA
		wantMessage string
		wantStep    string
		// 실패한 요청이 몇 번째 OTA 호출인지 (0은 등록).
		failedCall int
	}{
		{
			name:        "체크인 실패",
			ota:         &fakeOTA{checkInErrs: []error{serverErr}},
			wantMessage: "check-in failed, retrying next cycle",
			wantStep:    "check_in",
			failedCall:  1,
		},
		{
			name: "매니페스트 응답 검사 실패",
			ota: &fakeOTA{
				checkInResponses: []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}},
				manifestErrs:     []error{errors.New("manifest campaign id 8 does not match requested id 1")},
			},
			wantMessage: "fetch manifest failed, retrying next cycle",
			wantStep:    "manifest",
			failedCall:  2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			tt.ota.registerResponses = []otaclient.RegisterResponse{{VehicleToken: "tok-1"}}
			tt.ota.onCheckIn = func(n int) {
				if n == 1 {
					cancel()
				}
			}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			core, logs := observer.New(zap.WarnLevel)
			m := machine.New(tt.ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key", fastCheckIn)

			require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

			failures := logs.FilterMessage(tt.wantMessage).All()
			require.NotEmpty(t, failures)
			fields := failures[0].ContextMap()
			assert.Equal(t, tt.wantStep, fields["step"])
			require.Greater(t, len(tt.ota.requestIDs), tt.failedCall)
			assert.Contains(t, fields["error"], "ota request "+tt.ota.requestIDs[tt.failedCall])
		})
	}
}

// 요청마다 새 요청 ID를 보내 서버 로그에서 요청 하나를 구분할 수 있게 한다.
func TestMachine_Run_SendsUniqueRequestIDPerCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}, {VehicleToken: "tok-2"}},
		checkInErrs:       []error{&otaclient.APIError{StatusCode: 401, Code: otaclient.CodeUnauthorized}, nil},
	}
	ota.onCheckIn = func(n int) {
		if n == 1 {
			cancel()
		}
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, nil, testIdentity, "enroll-key", fastCheckIn)

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	// 등록, 401을 받은 체크인, 재등록, 다시 보낸 체크인.
	require.Len(t, ota.requestIDs, 4)
	seen := make(map[string]struct{})
	for _, requestID := range ota.requestIDs {
		assert.Regexp(t, `^[A-Za-z0-9._-]{1,64}$`, requestID, "서버가 받는 요청 ID 형식이어야 한다")
		seen[requestID] = struct{}{}
	}
	assert.Len(t, seen, len(ota.requestIDs))
}
