package machine_test

import (
	"context"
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
