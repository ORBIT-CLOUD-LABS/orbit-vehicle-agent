package machine_test

import (
	"context"
	"math"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/downloader"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/machine"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/state"
)

func TestMachine_Run_CheckInBackoffAndReset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	unavailable := &otaclient.APIError{StatusCode: http.StatusServiceUnavailable}
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{}, {}, {}, {}, {NextCheckInSeconds: 1}},
		checkInErrs: []error{
			&net.OpError{Op: "dial", Err: errBoom}, unavailable,
			&otaclient.APIError{StatusCode: http.StatusTooManyRequests}, unavailable, nil,
			&otaclient.APIError{StatusCode: http.StatusTooManyRequests, RetryAfter: 5 * time.Millisecond},
			&otaclient.APIError{StatusCode: http.StatusServiceUnavailable, RetryAfter: time.Hour}, nil,
		},
		onCheckIn: func(call int) {
			if call == 7 {
				cancel()
			}
		},
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	core, logs := observer.New(zap.WarnLevel)
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key",
		fastCheckIn, machine.WithRandSource(fixedSource(0)), machine.WithRetryBackoffMax(6*time.Millisecond))

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	assertRetryLog(t, logs, "check-in failed, retrying next cycle",
		[]int{1, 2, 3, 4, 1, 2}, []time.Duration{800 * time.Microsecond, 1600 * time.Microsecond, 3200 * time.Microsecond, 4800 * time.Microsecond, 5 * time.Millisecond, 6 * time.Millisecond})
	assert.GreaterOrEqual(t, ota.checkInTimes[5].Sub(ota.checkInTimes[4]), 800*time.Millisecond)
}

func TestMachine_Run_ManifestBackoffAcrossSuccessfulCheckIns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	unavailable := &otaclient.APIError{StatusCode: http.StatusServiceUnavailable}
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}},
		manifestErrs: []error{
			unavailable, unavailable, unavailable,
			&otaclient.APIError{StatusCode: http.StatusConflict, Code: otaclient.CodeNotUpdateTarget},
			unavailable, unavailable,
		},
		onGetManifest: func(call int) {
			if call == 5 {
				cancel()
			}
		},
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	core, logs := observer.New(zap.WarnLevel)
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key",
		fastCheckIn, machine.WithRandSource(fixedSource(0)))

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	assertRetryLog(t, logs, "fetch manifest failed, retrying next cycle",
		[]int{1, 2, 3, 1}, []time.Duration{800 * time.Microsecond, 1600 * time.Microsecond, 3200 * time.Microsecond, 800 * time.Microsecond})
	assert.Empty(t, logs.FilterMessage("check-in failed, retrying next cycle").All())
}

func TestMachine_Run_ManifestBackoffDoesNotDelayCheckIns(t *testing.T) {
	for _, status := range []state.Status{state.StatusIdle, state.StatusDownloading} {
		t.Run(string(status), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}},
				manifestErrs: []error{&otaclient.APIError{
					StatusCode: http.StatusServiceUnavailable, RetryAfter: time.Hour,
				}},
				onCheckIn: func(call int) {
					if call == 1 {
						cancel()
					}
				},
			}
			snap := state.Snapshot{VehicleID: "v1", Status: status, CurrentVersion: "1.0.0"}
			if status == state.StatusDownloading {
				snap.PendingUpdate = &state.PendingUpdate{CampaignID: 1, TargetVersion: "1.1.0"}
			}
			m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, &fakeStore{load: snap}, &fakeSignatureVerifier{}, nil, testIdentity, "enroll-key",
				fastCheckIn, machine.WithRandSource(fixedSource(0)))

			require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

			assert.Len(t, ota.checkInCalls, 2)
			assert.Equal(t, []int64{1}, ota.manifestCalls)
		})
	}
}

func TestMachine_Run_CheckInsDuringUpdateBackOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	unavailable := &otaclient.APIError{StatusCode: http.StatusServiceUnavailable}
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		respondCheckIn:    targetUntilUpdated,
		checkInErrs:       []error{nil, unavailable, unavailable, unavailable, nil},
		manifestResponses: []otaclient.Manifest{{
			CampaignID: 1, TargetVersion: "1.1.0", DownloadURL: "https://cdn.example/firmware",
		}},
		onCheckIn: func(call int) {
			if call >= 5 {
				cancel()
			}
		},
	}
	dl := &fakeDownloader{results: []downloader.Result{{Path: "/data/downloads/1.bin"}}}
	inst := &fakeInstaller{onInstall: waitForCheckIns(t, ota, 5)}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	core, logs := observer.New(zap.WarnLevel)
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key",
		checkInEveryMillisecond, machine.WithRandSource(fixedSource(0)))

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	assertRetryLog(t, logs, "check-in during update failed, retrying next cycle",
		[]int{1, 2, 3}, []time.Duration{800 * time.Microsecond, 1600 * time.Microsecond, 3200 * time.Microsecond})
}

func TestMachine_Run_ManifestRefreshBacksOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const retryAfter = 5 * time.Minute
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}},
		manifestResponses: []otaclient.Manifest{{
			CampaignID: 1, TargetVersion: "1.1.0", DownloadURL: "https://cdn.example/firmware",
			URLExpiresAt: time.Now().Add(-time.Hour),
		}},
		manifestErrs: []error{nil, &otaclient.APIError{StatusCode: http.StatusServiceUnavailable, RetryAfter: retryAfter}},
		onCheckIn: func(call int) {
			if call == 2 {
				cancel()
			}
		},
	}
	dl := &fakeDownloader{}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	core, logs := observer.New(zap.WarnLevel)
	m := machine.New(ota, dl, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key",
		fastCheckIn, machine.WithRandSource(fixedSource(0)))

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	assertRetryLog(t, logs, "refresh manifest failed, retrying next cycle", []int{1}, []time.Duration{retryAfter})
	assert.Equal(t, []int64{1, 1}, ota.manifestCalls)
	assert.Empty(t, dl.calls)
	assert.Len(t, ota.checkInCalls, 3)
}

func TestMachine_Run_DownloadBackoffAndReset(t *testing.T) {
	const message = "download failed, retrying after backoff"
	const us = time.Microsecond
	downloadFailed := &downloader.Error{Reason: downloader.FailureDownloadFailed, Err: errBoom}
	hashMismatch := &downloader.Error{Reason: downloader.FailureHashMismatch, Err: errBoom}
	tests := []struct {
		name         string
		downloadErrs []error
		campaigns    []int64 // 다운로드 순서대로 배정할 캠페인
		wantCounts   []int
		wantWaits    []time.Duration
	}{
		{
			name:         "연속 실패하면 상한까지 늘어남",
			downloadErrs: []error{downloadFailed},
			campaigns:    []int64{1},
			wantCounts:   []int{1, 2, 3, 4, 5},
			wantWaits:    []time.Duration{800 * us, 1600 * us, 3200 * us, 4800 * us, 4800 * us},
		},
		{
			name:         "해시 불일치도 연속 실패로 셈",
			downloadErrs: []error{downloadFailed, hashMismatch},
			campaigns:    []int64{1},
			wantCounts:   []int{1, 2},
			wantWaits:    []time.Duration{800 * us, 1600 * us},
		},
		{
			name:         "성공하면 되돌아감",
			downloadErrs: []error{downloadFailed, downloadFailed, nil, downloadFailed},
			campaigns:    []int64{1},
			wantCounts:   []int{1, 2, 1},
			wantWaits:    []time.Duration{800 * us, 1600 * us, 800 * us},
		},
		{
			name:         "캠페인이 바뀌면 되돌아감",
			downloadErrs: []error{downloadFailed},
			campaigns:    []int64{1, 1, 2},
			wantCounts:   []int{1, 2, 1},
			wantWaits:    []time.Duration{800 * us, 1600 * us, 800 * us},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			core, logs := observer.New(zap.WarnLevel)
			dl := &fakeDownloader{errs: tt.downloadErrs}
			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				respondCheckIn: func(otaclient.CheckInRequest) otaclient.CheckInResponse {
					return otaclient.CheckInResponse{UpdateTarget: true, CampaignID: pick(tt.campaigns, len(dl.calls))}
				},
				manifestResponses: manifestsFor(tt.campaigns),
				onCheckIn: func(int) {
					if logs.FilterMessage(message).Len() == len(tt.wantCounts) {
						cancel()
					}
				},
			}
			// 다운로드에 성공해도 설치를 실패시켜 같은 캠페인을 다시 받게 한다.
			inst := &fakeInstaller{errs: []error{errBoom}}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key",
				fastCheckIn, machine.WithRandSource(fixedSource(0)), machine.WithRetryBackoffMax(6*time.Millisecond))

			require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

			assertRetryLog(t, logs, message, tt.wantCounts, tt.wantWaits)
		})
	}
}

// 다운로드 재시도를 기다리는 동안에도 체크인은 정상 주기로 이어지고 실패 결과를
// 보고한다. 캠페인이 바뀌거나 대상에서 빠지면 더 기다리지 않는다.
func TestMachine_Run_DownloadBackoffDoesNotDelayCheckIns(t *testing.T) {
	target := func(campaignID int64) otaclient.CheckInResponse {
		return otaclient.CheckInResponse{UpdateTarget: true, CampaignID: campaignID}
	}
	first := target(1)
	first.NextCheckInSeconds = 1
	tests := []struct {
		name          string
		responses     []otaclient.CheckInResponse // 첫 체크인 뒤의 응답
		wantDownloads []int64
	}{
		{name: "같은 캠페인이면 기다림", responses: []otaclient.CheckInResponse{target(1)}, wantDownloads: []int64{1}},
		{name: "캠페인이 바뀌면 바로 받음", responses: []otaclient.CheckInResponse{target(1), target(2), {}}, wantDownloads: []int64{1, 2}},
		{name: "대상에서 빠졌다 돌아오면 바로 받음", responses: []otaclient.CheckInResponse{{}, target(1), {}}, wantDownloads: []int64{1, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInResponses:  append([]otaclient.CheckInResponse{first}, tt.responses...),
				manifestResponses: manifestsFor(tt.wantDownloads),
				onCheckIn: func(call int) {
					if call == 3 {
						cancel()
					}
				},
			}
			downloadFailed := &downloader.Error{Reason: downloader.FailureDownloadFailed, Err: errBoom}
			dl := &fakeDownloader{errs: []error{downloadFailed, nil}}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			// 다운로드 대기는 1.2초, 다음 체크인은 0.8초로 골라 대기 중에 체크인하게 한다.
			src := &sequenceSource{values: []uint64{math.MaxUint64, 0}}
			m := machine.New(ota, dl, &fakeInstaller{errs: []error{errBoom}}, store, &fakeSignatureVerifier{}, nil, testIdentity, "enroll-key",
				fastCheckIn, machine.WithRandSource(src))

			require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

			assert.Equal(t, tt.wantDownloads, dl.calls)
			require.Len(t, ota.checkInCalls, 4)
			reported := ota.checkInCalls[1].LastUpdate
			require.NotNil(t, reported)
			assert.Equal(t, string(state.FailureDownloadFailed), reported.FailureReason)
		})
	}
}

// manifestsFor는 campaignIDs 순서대로 내려 줄 매니페스트를 만든다.
func manifestsFor(campaignIDs []int64) []otaclient.Manifest {
	manifests := make([]otaclient.Manifest, 0, len(campaignIDs))
	for _, id := range campaignIDs {
		manifests = append(manifests, otaclient.Manifest{CampaignID: id, TargetVersion: "1.1.0", DownloadURL: "https://cdn.example/firmware"})
	}
	return manifests
}

func assertRetryLog(t *testing.T, logs *observer.ObservedLogs, message string, counts []int, waits []time.Duration) {
	t.Helper()
	entries := logs.FilterMessage(message).All()
	require.Len(t, entries, len(counts))
	for i, entry := range entries {
		fields := entry.ContextMap()
		assert.EqualValues(t, counts[i], fields["consecutive_failures"])
		assert.Equal(t, waits[i], fields["next_wait"])
	}
}
