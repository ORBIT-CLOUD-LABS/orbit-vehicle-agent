package machine_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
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

func TestMachine_Run_DownloadEdgePolicy(t *testing.T) {
	const (
		firmware = "firmware-image"
		timeout  = 0
	)
	now := time.Now()
	expired := now.Add(-time.Hour)
	valid := now.Add(time.Hour)
	tests := []struct {
		name             string
		edgeStatuses     [][]int
		freshEdges       []int
		initialExpiresAt time.Time
		freshExpiresAt   time.Time
		wantRequests     []int
		wantPaths        []string
		wantManifests    int
		wantResult       state.Result
		installErr       error
		hashMismatch     bool
	}{
		{
			name: "유효한 URL은 바로 요청", edgeStatuses: [][]int{{http.StatusOK}},
			initialExpiresAt: valid, wantRequests: []int{0}, wantPaths: []string{"/old"},
			wantManifests: 1, wantResult: state.ResultSucceeded,
		},
		{
			name: "만료 시 갱신한 URL만 요청", edgeStatuses: [][]int{{http.StatusOK}},
			initialExpiresAt: expired, freshExpiresAt: valid, wantRequests: []int{0}, wantPaths: []string{"/new"},
			wantManifests: 2, wantResult: state.ResultSucceeded,
		},
		{
			name: "갱신한 URL도 만료됐으면 Edge 요청 없이 실패", edgeStatuses: [][]int{{http.StatusOK}},
			initialExpiresAt: expired, freshExpiresAt: expired,
			wantManifests: 2, wantResult: state.ResultFailed,
		},
		{
			name: "만료로 갱신한 뒤 410을 받아도 다시 갱신하지 않음", edgeStatuses: [][]int{{http.StatusGone}, {http.StatusOK}},
			initialExpiresAt: expired, freshExpiresAt: valid, wantRequests: []int{0}, wantPaths: []string{"/new"},
			wantManifests: 2, wantResult: state.ResultFailed,
		},
		{
			name: "502 후 같은 Edge에서 성공", edgeStatuses: [][]int{{http.StatusBadGateway, http.StatusOK}, {http.StatusOK}},
			wantRequests: []int{0, 0}, wantManifests: 1, wantResult: state.ResultSucceeded,
		},
		{
			name: "504 재시도 초과 후 목록 순서대로 전환", edgeStatuses: [][]int{{http.StatusGatewayTimeout}, nil, {http.StatusOK}},
			wantRequests: []int{0, 0, 0, 1, 2}, wantManifests: 1, wantResult: state.ResultSucceeded,
		},
		{
			name:         "503과 500은 같은 Edge 재시도 없이 전환",
			edgeStatuses: [][]int{{http.StatusServiceUnavailable}, {http.StatusInternalServerError}, {http.StatusOK}},
			wantRequests: []int{0, 1, 2}, wantManifests: 1, wantResult: state.ResultSucceeded,
		},
		{
			name: "연결 실패 후 즉시 전환", edgeStatuses: [][]int{nil, {http.StatusOK}},
			wantRequests: []int{0, 1}, wantManifests: 1, wantResult: state.ResultSucceeded,
		},
		{
			name: "대체 Edge에서 받은 뒤 설치 실패에도 Edge를 보고", edgeStatuses: [][]int{nil, {http.StatusOK}},
			wantRequests: []int{0, 1}, wantManifests: 1, wantResult: state.ResultFailed, installErr: errBoom,
		},
		{
			name: "해시 불일치에도 파일을 받은 대체 Edge를 보고", edgeStatuses: [][]int{nil, {http.StatusOK}, {http.StatusOK}},
			wantRequests: []int{0, 1}, wantManifests: 1, wantResult: state.ResultFailed, hashMismatch: true,
		},
		{
			name: "타임아웃 후 즉시 전환", edgeStatuses: [][]int{{timeout}, {http.StatusOK}},
			wantRequests: []int{0, 1}, wantManifests: 1, wantResult: state.ResultSucceeded,
		},
		{
			name: "404는 즉시 실패", edgeStatuses: [][]int{{http.StatusNotFound}, {http.StatusOK}},
			wantRequests: []int{0}, wantManifests: 1, wantResult: state.ResultFailed,
		},
		{
			name: "대체 Edge의 404도 매니페스트 갱신 없이 종료", edgeStatuses: [][]int{nil, {http.StatusNotFound}, {http.StatusOK}},
			wantRequests: []int{0, 1}, wantManifests: 1, wantResult: state.ResultFailed,
		},
		{
			name: "403은 같은 Edge에서 새 URL로 재시도", edgeStatuses: [][]int{{http.StatusForbidden, http.StatusOK}, {http.StatusOK}},
			wantRequests: []int{0, 0}, wantPaths: []string{"/old", "/new"}, wantManifests: 2, wantResult: state.ResultSucceeded,
		},
		{
			name: "410이 반복되면 전환 없이 실패", edgeStatuses: [][]int{{http.StatusGone}, {http.StatusOK}},
			wantRequests: []int{0, 0}, wantPaths: []string{"/old", "/new"}, wantManifests: 2, wantResult: state.ResultFailed,
		},
		{
			name: "모든 Edge 실패 후 새 목록의 대체 Edge에서 성공", edgeStatuses: [][]int{nil, nil, nil, {http.StatusOK}},
			freshEdges: []int{2, 3}, wantRequests: []int{0, 1, 2, 3}, wantPaths: []string{"/old", "/old-fallback", "/new", "/new-fallback"},
			wantManifests: 2, wantResult: state.ResultSucceeded,
		},
		{
			name: "새 목록에서도 모든 Edge가 실패하면 종료", edgeStatuses: [][]int{nil, nil, nil, nil},
			freshEdges: []int{2, 3}, wantRequests: []int{0, 1, 2, 3},
			wantManifests: 2, wantResult: state.ResultFailed,
		},
		{
			name: "모든 Edge 실패로 갱신한 뒤 403을 받아도 다시 갱신하지 않음", edgeStatuses: [][]int{nil, nil, {http.StatusForbidden}, {http.StatusOK}},
			freshEdges: []int{2, 3}, wantRequests: []int{0, 1, 2},
			wantManifests: 2, wantResult: state.ResultFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hosts := make(map[string]int)
			var urls []string
			var closedEdges []*httptest.Server
			for edge, statuses := range tt.edgeStatuses {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					status := pick(statuses, int(requests.Add(1)-1))
					if status == timeout {
						<-r.Context().Done()
						return
					}
					w.WriteHeader(status)
					if status == http.StatusOK {
						_, _ = fmt.Fprint(w, firmware)
					}
				}))
				t.Cleanup(server.Close)
				if len(statuses) == 0 {
					closedEdges = append(closedEdges, server)
				}
				urls = append(urls, server.URL)
				hosts[server.Listener.Addr().String()] = edge
			}
			for _, server := range closedEdges {
				server.Close()
			}

			transport := http.DefaultTransport.(*http.Transport).Clone()
			t.Cleanup(transport.CloseIdleConnections)
			var requests []int
			var paths []string
			client := &http.Client{
				Timeout: 500 * time.Millisecond,
				Transport: edgeRoundTripper(func(req *http.Request) (*http.Response, error) {
					requests = append(requests, hosts[req.URL.Host])
					paths = append(paths, req.URL.Path)
					return transport.RoundTrip(req)
				}),
			}
			manifest := otaclient.Manifest{
				CampaignID: 1, TargetVersion: "1.1.0",
				FileSize: int64(len(firmware)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(firmware))),
				DownloadURL:  urls[0] + "/old",
				URLExpiresAt: tt.initialExpiresAt,
				Edge:         &otaclient.ManifestEdge{EdgeID: "edge-0"},
			}
			if tt.hashMismatch {
				manifest.SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte("different-firmware")))
			}
			oldURLs := urls
			if len(tt.freshEdges) > 0 {
				oldURLs = urls[:2]
			}
			for i, url := range oldURLs[1:] {
				manifest.FallbackURLs = append(manifest.FallbackURLs, otaclient.FallbackURL{
					URL: url + "/old-fallback", EdgeID: fmt.Sprintf("edge-%d", i+1),
				})
			}
			fresh := manifest
			fresh.DownloadURL = urls[0] + "/new"
			fresh.URLExpiresAt = tt.freshExpiresAt
			if len(tt.freshEdges) > 0 {
				fresh.DownloadURL = urls[tt.freshEdges[0]] + "/new"
				fresh.Edge = &otaclient.ManifestEdge{EdgeID: fmt.Sprintf("edge-%d", tt.freshEdges[0])}
				fresh.FallbackURLs = nil
				for _, edge := range tt.freshEdges[1:] {
					fresh.FallbackURLs = append(fresh.FallbackURLs, otaclient.FallbackURL{
						URL: urls[edge] + "/new-fallback", EdgeID: fmt.Sprintf("edge-%d", edge),
					})
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}, {}},
				manifestResponses: []otaclient.Manifest{manifest, fresh},
				onCheckIn: func(call int) {
					if call == 1 {
						cancel()
					}
				},
			}
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			inst := &fakeInstaller{errs: []error{tt.installErr}}
			m := machine.New(ota, downloader.New(t.TempDir(), client), inst, store, &fakeSignatureVerifier{}, nil, testIdentity, "enroll-key", fastCheckIn)

			require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

			require.Equal(t, tt.wantRequests, requests)
			assert.Len(t, ota.manifestCalls, tt.wantManifests)
			if tt.wantPaths != nil {
				assert.Equal(t, tt.wantPaths, paths)
			}
			require.Len(t, ota.checkInCalls, 2)
			update := ota.checkInCalls[1].LastUpdate
			require.NotNil(t, update)
			assert.Equal(t, string(tt.wantResult), update.Result)
			if tt.hashMismatch {
				assert.Equal(t, string(state.FailureHashMismatch), update.FailureReason)
				assert.Equal(t, "edge-1", update.EdgeID)
				assert.Empty(t, inst.calls)
				return
			}
			if tt.installErr != nil {
				assert.Equal(t, string(state.FailureInstallFailed), update.FailureReason)
			} else if tt.wantResult == state.ResultFailed {
				assert.Equal(t, string(state.FailureDownloadFailed), update.FailureReason)
				assert.Empty(t, update.EdgeID)
				assert.Empty(t, inst.calls)
				return
			}
			wantEdgeID := fmt.Sprintf("edge-%d", tt.wantRequests[len(tt.wantRequests)-1])
			assert.Equal(t, wantEdgeID, update.EdgeID)
			require.GreaterOrEqual(t, len(store.saves), 2)
			installing := store.saves[1]
			assert.Equal(t, state.StatusInstalling, installing.Status)
			require.NotNil(t, installing.PendingUpdate)
			assert.Equal(t, wantEdgeID, installing.PendingUpdate.EdgeID)
		})
	}
}

// 첫 Edge가 본문을 보내다 연결을 닫지 않고 멈추면, 유휴 타임아웃으로 끊고
// 매니페스트를 다시 받지 않고 다음 Edge에서 받는다.
func TestMachine_Run_StalledBodySwitchesEdge(t *testing.T) {
	const firmware = "firmware-image"
	const offset = len(firmware) / 2
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, firmware[:offset])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer stalled.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, fmt.Sprintf("bytes=%d-", offset), r.Header.Get("Range"))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(firmware)-1, len(firmware)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = fmt.Fprint(w, firmware[offset:])
	}))
	defer healthy.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}, {}},
		manifestResponses: []otaclient.Manifest{{
			CampaignID: 1, TargetVersion: "1.1.0",
			FileSize: int64(len(firmware)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(firmware))),
			DownloadURL:  stalled.URL,
			Edge:         &otaclient.ManifestEdge{EdgeID: "edge-0"},
			FallbackURLs: []otaclient.FallbackURL{{URL: healthy.URL, EdgeID: "edge-1"}},
		}},
		onCheckIn: func(call int) {
			if call == 1 {
				cancel()
			}
		},
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	// 전체 시간 제한이 없는 클라이언트를 써서, 유휴 타임아웃만으로 끊기는지 본다.
	dl := downloader.New(t.TempDir(), &http.Client{}, downloader.WithIdleTimeout(50*time.Millisecond))
	core, logs := observer.New(zap.InfoLevel)
	m := machine.New(ota, dl, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key", fastCheckIn)

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	assert.Len(t, ota.manifestCalls, 1)
	require.Len(t, ota.checkInCalls, 2)
	update := ota.checkInCalls[1].LastUpdate
	require.NotNil(t, update)
	assert.Equal(t, string(state.ResultSucceeded), update.Result)
	assert.Equal(t, "edge-1", update.EdgeID)
	completed := logs.FilterMessage("download completed").All()
	require.Len(t, completed, 1)
	assert.Equal(t, int64(offset), completed[0].ContextMap()["resumedFrom"])
}

func TestMachine_Run_InvalidContentRangeSwitchesEdge(t *testing.T) {
	const firmware = "firmware-image"
	const offset = 5
	dataDir := t.TempDir()
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/interrupted":
			assert.Empty(t, r.Header.Get("Range"))
			w.Header().Set("Content-Length", fmt.Sprint(len(firmware)))
			_, _ = fmt.Fprint(w, firmware[:offset])
		case "/invalid":
			assert.Equal(t, "bytes=5-", r.Header.Get("Range"))
			w.Header().Set("Content-Range", "bytes 6-13/14")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = fmt.Fprint(w, firmware[offset+1:])
		case "/healthy":
			assert.Equal(t, "bytes=5-", r.Header.Get("Range"))
			partial, err := os.ReadFile(filepath.Join(dataDir, "downloads", "1.bin.tmp"))
			assert.NoError(t, err)
			assert.Equal(t, firmware[:offset], string(partial))
			w.Header().Set("Content-Range", "bytes 5-13/14")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = fmt.Fprint(w, firmware[offset:])
		default:
			t.Errorf("unexpected download path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := &http.Client{
		Transport: edgeRoundTripper(func(req *http.Request) (*http.Response, error) {
			requests = append(requests, req.URL.Path)
			return server.Client().Transport.RoundTrip(req)
		}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}, {}},
		manifestResponses: []otaclient.Manifest{{
			CampaignID: 1, TargetVersion: "1.1.0",
			FileSize: int64(len(firmware)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(firmware))),
			DownloadURL: server.URL + "/interrupted",
			FallbackURLs: []otaclient.FallbackURL{
				{URL: server.URL + "/invalid", EdgeID: "edge-invalid"},
				{URL: server.URL + "/healthy", EdgeID: "edge-healthy"},
			},
		}},
		onCheckIn: func(call int) {
			if call == 1 {
				cancel()
			}
		},
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	inst := &fakeInstaller{}
	m := machine.New(ota, downloader.New(dataDir, client), inst, store, &fakeSignatureVerifier{}, nil, testIdentity, "enroll-key", fastCheckIn)

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	assert.Equal(t, []string{"/interrupted", "/invalid", "/healthy"}, requests)
	assert.Len(t, ota.manifestCalls, 1)
	assert.Len(t, inst.calls, 1)
	require.Len(t, ota.checkInCalls, 2)
	update := ota.checkInCalls[1].LastUpdate
	require.NotNil(t, update)
	assert.Equal(t, string(state.ResultSucceeded), update.Result)
	assert.Equal(t, "edge-healthy", update.EdgeID)
}

func TestMachine_Run_ResumeAfterManifestRefresh(t *testing.T) {
	const firmware = "firmware-image"
	const offset = 5
	tests := []struct {
		name       string
		firmware   string
		status     int
		wantOffset int
	}{
		{name: "같은 해시라면 이어받기", firmware: firmware, status: http.StatusPartialContent, wantOffset: offset},
		{name: "해시가 바뀌면 처음부터 받기", firmware: "updated-image!", status: http.StatusOK},
		{name: "다운로드 실패로 IDLE이 돼도 부분 파일 유지", firmware: firmware, status: http.StatusNotFound, wantOffset: offset},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/old" {
					assert.Empty(t, r.Header.Get("Range"))
					w.Header().Set("Content-Length", fmt.Sprint(len(firmware)))
					_, _ = fmt.Fprint(w, firmware[:offset])
					return
				}
				assert.Equal(t, "/fresh", r.URL.Path)
				if tt.wantOffset > 0 {
					assert.Equal(t, "bytes=5-", r.Header.Get("Range"))
					assert.FileExists(t, filepath.Join(dataDir, "downloads", "1.bin.tmp"))
				} else {
					assert.Empty(t, r.Header.Get("Range"))
				}
				if tt.status == http.StatusPartialContent {
					w.Header().Set("Content-Range", "bytes 5-13/14")
				}
				w.WriteHeader(tt.status)
				if tt.status != http.StatusNotFound {
					_, _ = fmt.Fprint(w, tt.firmware[tt.wantOffset:])
				}
			}))
			defer server.Close()

			old := otaclient.Manifest{
				CampaignID: 1, TargetVersion: "1.1.0", DownloadURL: server.URL + "/old",
				FileSize: int64(len(firmware)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(firmware))),
			}
			fresh := old
			fresh.DownloadURL = server.URL + "/fresh"
			fresh.FileSize = int64(len(tt.firmware))
			fresh.SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(tt.firmware)))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}, {}},
				manifestResponses: []otaclient.Manifest{old, fresh},
				onCheckIn: func(call int) {
					if call == 1 {
						cancel()
					}
				},
			}
			dl := downloader.New(dataDir, server.Client())
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			inst := &fakeInstaller{}
			core, logs := observer.New(zap.InfoLevel)
			m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key", fastCheckIn)

			require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

			assert.Equal(t, []int64{1, 1}, ota.manifestCalls)
			final, ok := store.lastSave()
			require.True(t, ok)
			assert.Equal(t, state.StatusIdle, final.Status)
			require.Len(t, ota.checkInCalls, 2)
			update := ota.checkInCalls[1].LastUpdate
			require.NotNil(t, update)
			completed := logs.FilterMessage("download completed").All()
			if tt.status == http.StatusNotFound {
				assert.FileExists(t, dl.Path(1)+".tmp")
				assert.Empty(t, completed)
				assert.Empty(t, inst.calls)
				assert.Equal(t, string(state.FailureDownloadFailed), update.FailureReason)
				return
			}
			assert.NoDirExists(t, filepath.Dir(dl.Path(1)))
			assert.Equal(t, string(state.ResultSucceeded), update.Result)
			assert.Len(t, inst.calls, 1)
			require.Len(t, completed, 1)
			assert.Equal(t, int64(tt.wantOffset), completed[0].ContextMap()["resumedFrom"])
		})
	}
}

// 다운로드 실패로 IDLE이 된 뒤 같은 캠페인을 다시 받으면 남은 부분부터 이어받고,
// 캠페인이 바뀌거나 대상에서 빠지면 부분 파일을 지우고 처음부터 받는다.
func TestMachine_Run_ResumeAfterDownloadFailure(t *testing.T) {
	const firmware = "firmware-image"
	const offset = 5
	target := func(campaignID int64) otaclient.CheckInResponse {
		return otaclient.CheckInResponse{UpdateTarget: true, CampaignID: campaignID}
	}
	tests := []struct {
		name         string
		responses    []otaclient.CheckInResponse // 실패 뒤 체크인 응답
		invalidRange bool                        // 두 번째 요청에 틀린 Content-Range로 응답
		wantCampaign int64
		wantOffset   int
	}{
		{name: "같은 캠페인이면 이어받기", responses: []otaclient.CheckInResponse{target(1)}, wantCampaign: 1, wantOffset: offset},
		{name: "Content-Range가 틀리면 처음부터 받기", responses: []otaclient.CheckInResponse{target(1)}, invalidRange: true, wantCampaign: 1},
		{name: "캠페인이 바뀌면 처음부터 받기", responses: []otaclient.CheckInResponse{target(2)}, wantCampaign: 2},
		{name: "대상에서 빠졌다 돌아오면 처음부터 받기", responses: []otaclient.CheckInResponse{{}, target(1)}, wantCampaign: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			partial := filepath.Join(dataDir, "downloads", "1.bin.tmp")
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch requests.Add(1) {
				case 1: // 받다가 끊긴다.
					w.Header().Set("Content-Length", fmt.Sprint(len(firmware)))
					_, _ = fmt.Fprint(w, firmware[:offset])
				case 2: // 매니페스트를 새로 받은 뒤에도 실패해 DOWNLOAD_FAILED가 된다.
					if tt.invalidRange {
						w.Header().Set("Content-Range", "bytes 0-13/14")
						w.WriteHeader(http.StatusPartialContent)
						return
					}
					w.WriteHeader(http.StatusNotFound)
				case 3:
					if tt.wantOffset == 0 {
						assert.Empty(t, r.Header.Get("Range"))
						assert.NoFileExists(t, partial)
						_, _ = fmt.Fprint(w, firmware)
						return
					}
					assert.Equal(t, "bytes=5-", r.Header.Get("Range"))
					w.Header().Set("Content-Range", "bytes 5-13/14")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = fmt.Fprint(w, firmware[offset:])
				default:
					t.Error("unexpected download request")
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer server.Close()

			manifest := otaclient.Manifest{
				CampaignID: 1, TargetVersion: "1.1.0", DownloadURL: server.URL,
				FileSize: int64(len(firmware)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(firmware))),
			}
			last := manifest
			last.CampaignID = tt.wantCampaign
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ota := &fakeOTA{
				registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
				checkInResponses:  append([]otaclient.CheckInResponse{target(1)}, tt.responses...),
				manifestResponses: []otaclient.Manifest{manifest, manifest, last},
			}
			ota.onCheckIn = func(call int) {
				if update := ota.checkInAt(call).LastUpdate; update != nil && update.Result == string(state.ResultSucceeded) {
					cancel()
				}
			}
			dl := downloader.New(dataDir, server.Client())
			store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
			core, logs := observer.New(zap.InfoLevel)
			m := machine.New(ota, dl, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key", fastCheckIn)

			require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

			assert.Equal(t, int32(3), requests.Load())
			// 마지막 체크인에서 취소한 뒤 매니페스트를 한 번 더 요청할 수 있어 앞 3번만 본다.
			require.GreaterOrEqual(t, len(ota.manifestCalls), 3)
			assert.Equal(t, []int64{1, 1, tt.wantCampaign}, ota.manifestCalls[:3])
			assert.NoDirExists(t, filepath.Dir(partial))
			completed := logs.FilterMessage("download completed").All()
			require.Len(t, completed, 1)
			assert.Equal(t, int64(tt.wantOffset), completed[0].ContextMap()["resumedFrom"])
		})
	}
}

func TestMachine_Run_ResumeDownloadOnRestart(t *testing.T) {
	const firmware = "firmware-image"
	const offset = 5
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch requests.Add(1) {
		case 1:
			assert.Empty(t, r.Header.Get("Range"))
			w.Header().Set("Content-Length", fmt.Sprint(len(firmware)))
			_, _ = fmt.Fprint(w, firmware[:offset])
		case 2:
			assert.Equal(t, "bytes=5-", r.Header.Get("Range"))
			w.WriteHeader(http.StatusBadGateway)
		case 3:
			assert.Equal(t, "bytes=5-", r.Header.Get("Range"))
			w.Header().Set("Content-Range", "bytes 5-13/14")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = fmt.Fprint(w, firmware[offset:])
		default:
			t.Error("unexpected download request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	dataDir := t.TempDir()
	store := state.NewStore(dataDir, "v1")
	manifest := otaclient.Manifest{
		CampaignID: 1, TargetVersion: "1.1.0", DownloadURL: server.URL,
		FileSize: int64(len(firmware)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(firmware))),
	}
	require.NoError(t, store.Save(context.Background(), state.Snapshot{
		VehicleID: "v1", Status: state.StatusDownloading, CurrentVersion: "1.0.0",
		PendingUpdate: &state.PendingUpdate{CampaignID: 1, TargetVersion: "1.1.0"},
	}))
	firstDownloader := downloader.New(dataDir, server.Client())
	_, err := firstDownloader.Download(context.Background(), 1, manifest.DownloadURL, manifest.FileSize, manifest.SHA256)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		manifestResponses: []otaclient.Manifest{manifest},
		onCheckIn:         func(int) { cancel() },
	}
	inst := &fakeInstaller{}
	core, logs := observer.New(zap.InfoLevel)
	dl := downloader.New(dataDir, server.Client())
	m := machine.New(ota, dl, inst, state.NewStore(dataDir, "v1"), &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key", fastCheckIn)

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	assert.Equal(t, int32(3), requests.Load())
	assert.Equal(t, []int64{1}, ota.manifestCalls)
	assert.Len(t, inst.calls, 1)
	assert.NoDirExists(t, filepath.Dir(dl.Path(1)))
	require.Len(t, ota.checkInCalls, 1)
	update := ota.checkInCalls[0].LastUpdate
	require.NotNil(t, update)
	assert.Equal(t, string(state.ResultSucceeded), update.Result)
	completed := logs.FilterMessage("download completed").All()
	require.Len(t, completed, 1)
	assert.Equal(t, int64(offset), completed[0].ContextMap()["resumedFrom"])
}

// MANIFEST-REQ-001: 다운로드 중 다시 받은 매니페스트가 일시 중지(409
// CAMPAIGN_PAUSED)면 실패 결과 없이 IDLE로 돌아간다. 코드별 분류는
// TestMachine_Run_ManifestNotTarget_GoesIdleWithoutFailureResult가 검증한다.
func TestMachine_Run_ManifestRefreshPaused_GoesIdleWithoutFailureResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// URL이 이미 만료된 매니페스트로 시작해, Edge 요청 없이 바로 매니페스트를 다시 받게 한다.
	expired := otaclient.Manifest{
		CampaignID: 1, TargetVersion: "1.1.0", FileSize: 10, SHA256: "abc",
		DownloadURL: "https://cdn.example/cmp-1", URLExpiresAt: time.Now().Add(-time.Hour),
	}
	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}, {}},
		manifestResponses: []otaclient.Manifest{expired, {}},
		manifestErrs:      []error{nil, &otaclient.APIError{StatusCode: http.StatusConflict, Code: otaclient.CodeCampaignPaused}},
		onCheckIn: func(call int) {
			if call == 1 {
				cancel()
			}
		},
	}
	dl := &fakeDownloader{}
	inst := &fakeInstaller{}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	m := machine.New(ota, dl, inst, store, &fakeSignatureVerifier{}, nil, testIdentity, "enroll-key", fastCheckIn)

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	assert.Len(t, ota.manifestCalls, 2, "최초 요청 + 만료로 인한 재요청")
	final, ok := store.lastSave()
	require.True(t, ok)
	assert.Equal(t, state.StatusIdle, final.Status)
	assert.Nil(t, final.PendingUpdate)
	assert.Nil(t, final.LastUpdate, "일시 중지는 실패 결과를 남기지 않아야 한다")
	require.Len(t, ota.checkInCalls, 2)
	assert.Nil(t, ota.checkInCalls[1].LastUpdate, "다음 체크인에 실패를 보고하지 않아야 한다")
	assert.Empty(t, dl.calls)
	assert.Empty(t, inst.calls)
}

// 다음 Edge로 넘어갈 때 버리는 실패와, 실제로 파일을 받은 Edge를 로그로 남긴다.
func TestMachine_Run_LogsEdgeSwitchAndDownload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ota := &fakeOTA{
		registerResponses: []otaclient.RegisterResponse{{VehicleToken: "tok-1"}},
		checkInResponses:  []otaclient.CheckInResponse{{UpdateTarget: true, CampaignID: 1}, {}},
		manifestResponses: []otaclient.Manifest{{
			CampaignID:    1,
			TargetVersion: "1.1.0",
			Edge:          &otaclient.ManifestEdge{EdgeID: "edge-seoul"},
			DownloadURL:   "https://cdn-seoul.example/cmp-1",
			FallbackURLs:  []otaclient.FallbackURL{{EdgeID: "edge-daejeon", URL: "https://cdn-daejeon.example/cmp-1"}},
		}},
	}
	ota.onCheckIn = func(n int) {
		if n == 1 {
			cancel()
		}
	}
	dl := &fakeDownloader{
		results: []downloader.Result{{}, {Path: "/data/downloads/1.bin", Size: 10}},
		errs:    []error{&downloader.HTTPError{StatusCode: http.StatusServiceUnavailable}, nil},
	}
	store := &fakeStore{load: state.Snapshot{VehicleID: "v1", Status: state.StatusIdle, CurrentVersion: "1.0.0"}}
	core, logs := observer.New(zap.InfoLevel)
	m := machine.New(ota, dl, &fakeInstaller{}, store, &fakeSignatureVerifier{}, zap.New(core), testIdentity, "enroll-key", fastCheckIn)

	require.ErrorIs(t, runMachine(t, m, ctx, "1.0.0"), context.Canceled)

	switches := logs.FilterMessage("switching download edge").All()
	require.Len(t, switches, 1)
	assert.Equal(t, zap.WarnLevel, switches[0].Level)
	assert.Equal(t, "download", switches[0].ContextMap()["step"])
	assert.Equal(t, "edge-seoul", switches[0].ContextMap()["edgeId"])
	assert.Equal(t, "edge-daejeon", switches[0].ContextMap()["nextEdgeId"])

	completed := logs.FilterMessage("download completed").All()
	require.Len(t, completed, 1)
	assert.Equal(t, "edge-daejeon", completed[0].ContextMap()["edgeId"])
}

type edgeRoundTripper func(*http.Request) (*http.Response, error)

func (rt edgeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return rt(req)
}
