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
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/machine"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/state"
)

func TestMachine_Run_RetriesStartupRegistrationBeforeCheckIn(t *testing.T) {
	tests := []struct {
		name   string
		first  error
		second error
	}{
		{"DNS 장애와 서비스 중단", &net.DNSError{Name: "ota.example", Err: "no such host"}, &otaclient.APIError{StatusCode: http.StatusServiceUnavailable}},
		{"연결 오류와 요청 제한", &net.OpError{Op: "dial", Err: errBoom}, &otaclient.APIError{StatusCode: http.StatusTooManyRequests}},
		{"요청 시간 초과와 게이트웨이 오류", context.DeadlineExceeded, &otaclient.APIError{StatusCode: http.StatusBadGateway}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{}, {}, {VehicleToken: "tok-1"}},
				registerErrs:      []error{tt.first, tt.second, nil},
				onCheckIn:         func(int) { cancel() },
			}
			core, logs := observer.New(zap.WarnLevel)
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key",
				machine.WithRegistrationRetry(2*time.Millisecond, 3*time.Millisecond), machine.WithRandSource(fixedSource(math.MaxUint64)))

			require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

			assert.Len(t, ota.registerCalls, 3)
			assert.Equal(t, []string{"tok-1"}, ota.checkInTokens)
			require.Len(t, ota.requestIDs, 4)
			assert.NotEqual(t, ota.requestIDs[0], ota.requestIDs[1])
			assert.NotEqual(t, ota.requestIDs[1], ota.requestIDs[2])
			entries := logs.FilterMessage("startup registration failed, retrying").All()
			require.Len(t, entries, 2)
			for i, want := range []time.Duration{2400 * time.Microsecond, 3 * time.Millisecond} {
				assert.Equal(t, zap.WarnLevel, entries[i].Level)
				fields := entries[i].ContextMap()
				assert.Equal(t, "register", fields["step"])
				assert.EqualValues(t, i+1, fields["retry_attempt"])
				assert.Equal(t, want, fields["next_wait"])
			}
		})
	}
}

func TestMachine_Run_CancelsStartupRegistrationBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ota := &fakeOTA{
		registerErrs: []error{&otaclient.APIError{StatusCode: http.StatusServiceUnavailable}},
	}
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message == "startup registration failed, retrying" {
			time.AfterFunc(10*time.Millisecond, cancel)
		}
		return nil
	}))
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, &fakeDownloader{}, &fakeInstaller{}, store, &fakeSignatureVerifier{}, logger, testIdentity, "enroll-key")

	err := runMachine(t, m, ctx, "1.0.0")

	require.ErrorIs(t, err, context.Canceled)
	assert.Len(t, ota.registerCalls, 1)
	assert.Empty(t, ota.checkInCalls)
	assert.Len(t, logs.FilterMessage("startup registration failed, retrying").All(), 1)
}
