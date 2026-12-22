package machine_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/downloader"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/firmwaresignature"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/installer"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/state"
)

// fakeOTA는 machine.OTAClient의 손으로 만든 테스트 대역이다. 메서드마다 미리
// 정한 결과를 순서대로 쓰고, 다 쓰면 마지막 결과를 반복한다.
// onCheckIn/onGetManifest로 호출에 반응할 수 있다(예: 검증할 상황이 일어난 뒤
// 구동 중인 context를 취소). 업데이트 중 체크인 goroutine과 업데이트가 함께
// 부르므로 기록은 mu로 보호하고, 콜백은 mu 밖에서 부른다. 테스트는 Run이
// 반환된 뒤에 필드를 읽는다.
type fakeOTA struct {
	mu sync.Mutex

	registerResponses []otaclient.RegisterResponse
	registerErrs      []error
	registerCalls     []otaclient.RegisterRequest

	checkInResponses []otaclient.CheckInResponse
	// respondCheckIn이 있으면 checkInResponses 대신 요청을 보고 응답을 정한다.
	// 업데이트 중 체크인이 몇 번 끼어들지 모르는 테스트가 index 대신 쓴다.
	respondCheckIn func(req otaclient.CheckInRequest) otaclient.CheckInResponse
	checkInErrs    []error
	checkInCalls   []otaclient.CheckInRequest
	checkInTokens  []string
	// checkInTimes는 체크인을 받은 시각이다. 체크인 사이 간격을 검증할 때 쓴다.
	checkInTimes []time.Time
	onCheckIn    func(call int)

	manifestResponses []otaclient.Manifest
	manifestErrs      []error
	manifestCalls     []int64
	manifestTokens    []string
	onGetManifest     func(call int)

	// requestIDs는 호출 순서대로 ctx에 담겨 온 요청 ID다.
	requestIDs []string
}

func (f *fakeOTA) recordRequestID(ctx context.Context) {
	f.requestIDs = append(f.requestIDs, otaclient.RequestID(ctx))
}

func (f *fakeOTA) Register(ctx context.Context, _ string, req otaclient.RegisterRequest) (otaclient.RegisterResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordRequestID(ctx)
	i := len(f.registerCalls)
	f.registerCalls = append(f.registerCalls, req)
	return pick(f.registerResponses, i), pick(f.registerErrs, i)
}

func (f *fakeOTA) CheckIn(ctx context.Context, _, vehicleToken string, req otaclient.CheckInRequest) (otaclient.CheckInResponse, error) {
	f.mu.Lock()
	f.recordRequestID(ctx)
	i := len(f.checkInCalls)
	f.checkInCalls = append(f.checkInCalls, req)
	f.checkInTokens = append(f.checkInTokens, vehicleToken)
	f.checkInTimes = append(f.checkInTimes, time.Now())
	resp, err := pick(f.checkInResponses, i), pick(f.checkInErrs, i)
	if f.respondCheckIn != nil {
		resp = f.respondCheckIn(req)
	}
	f.mu.Unlock()

	if f.onCheckIn != nil {
		f.onCheckIn(i)
	}
	return resp, err
}

func (f *fakeOTA) GetManifest(ctx context.Context, _ string, campaignID int64, vehicleToken string) (otaclient.Manifest, error) {
	f.mu.Lock()
	f.recordRequestID(ctx)
	i := len(f.manifestCalls)
	f.manifestCalls = append(f.manifestCalls, campaignID)
	f.manifestTokens = append(f.manifestTokens, vehicleToken)
	resp, err := pick(f.manifestResponses, i), pick(f.manifestErrs, i)
	f.mu.Unlock()

	if f.onGetManifest != nil {
		f.onGetManifest(i)
	}
	return resp, err
}

// checkInCount는 지금까지 받은 체크인 수를 반환한다. Run이 도는 중에 읽을 때 쓴다.
func (f *fakeOTA) checkInCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.checkInCalls)
}

// checkInAt은 i번째 체크인 요청을 반환한다. Run이 도는 중에 읽을 때 쓴다.
func (f *fakeOTA) checkInAt(i int) otaclient.CheckInRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.checkInCalls[i]
}

// targetOf는 campaignID의 업데이트 대상이라는 체크인 응답을 만든다.
func targetOf(campaignID int64) otaclient.CheckInResponse {
	return otaclient.CheckInResponse{UpdateTarget: true, CampaignID: campaignID}
}

// pick은 items[i]를 반환한다. i가 범위를 넘으면 마지막 항목을, items가 비어
// 있으면 zero value를 반환한다.
func pick[T any](items []T, i int) T {
	if len(items) == 0 {
		var zero T
		return zero
	}
	if i >= len(items) {
		i = len(items) - 1
	}
	return items[i]
}

// fakeDownloader는 machine.Downloader의 손으로 만든 테스트 대역이다.
type fakeDownloader struct {
	results []downloader.Result
	errs    []error
	calls   []int64 // 호출된 campaignID 목록
	path    string

	clearErr   error
	clearCalls int
	onClear    func()
	onDownload func()
}

func (f *fakeDownloader) Clear(context.Context) error {
	f.clearCalls++
	if f.onClear != nil {
		f.onClear()
	}
	return f.clearErr
}

func (f *fakeDownloader) Download(_ context.Context, campaignID int64, _ string, _ int64, _ string) (downloader.Result, error) {
	i := len(f.calls)
	f.calls = append(f.calls, campaignID)
	if f.onDownload != nil {
		f.onDownload()
	}
	return pick(f.results, i), pick(f.errs, i)
}

func (f *fakeDownloader) Path(campaignID int64) string {
	if f.path != "" {
		return f.path
	}
	return "/data/downloads/" + strconv.FormatInt(campaignID, 10) + ".bin"
}

type signatureCall struct {
	keyID     string
	signature string
	metadata  firmwaresignature.Metadata
}

type fakeSignatureVerifier struct {
	err        error
	calls      []signatureCall
	knownKeyID string
}

func (f *fakeSignatureVerifier) HasKey(keyID string) bool {
	return keyID != "" && keyID == f.knownKeyID
}

func (f *fakeSignatureVerifier) Verify(keyID, signature string, metadata firmwaresignature.Metadata) error {
	f.calls = append(f.calls, signatureCall{keyID: keyID, signature: signature, metadata: metadata})
	return f.err
}

// fakeInstaller는 machine.Installer의 손으로 만든 테스트 대역이다.
type fakeInstaller struct {
	results []installer.Result
	errs    []error
	calls   []string // 호출된 sourcePath 목록
	// onInstall은 결과를 돌려주기 전에 불린다. 설치 중 종료 신호를 흉내 내려고
	// ctx를 취소할 때 쓴다.
	onInstall func()
}

func (f *fakeInstaller) Install(_ context.Context, sourcePath string) (installer.Result, error) {
	i := len(f.calls)
	f.calls = append(f.calls, sourcePath)
	if f.onInstall != nil {
		f.onInstall()
	}
	return pick(f.results, i), pick(f.errs, i)
}

// fakeStore는 machine.StateStore의 손으로 만든 테스트 대역이다. Load는
// initialVersion을 무시하고 load를 그대로 반환한다(테스트가 머신의 시작
// 스냅샷을 직접 정한다). failSave가 true를 반환하는 스냅샷은 저장에 실패한다.
type fakeStore struct {
	load     state.Snapshot
	loadErr  error
	failSave func(snap state.Snapshot) bool
	saves    []state.Snapshot
}

func (f *fakeStore) Load(_ context.Context, _ string) (state.Snapshot, error) {
	return f.load, f.loadErr
}

func (f *fakeStore) Save(_ context.Context, snap state.Snapshot) error {
	if f.failSave != nil && f.failSave(snap) {
		return errBoom
	}
	f.saves = append(f.saves, snap)
	return nil
}

// lastSave는 마지막으로 저장된 스냅샷을 반환한다. 저장된 적이 없으면 false를
// 반환한다.
func (f *fakeStore) lastSave() (state.Snapshot, bool) {
	if len(f.saves) == 0 {
		return state.Snapshot{}, false
	}
	return f.saves[len(f.saves)-1], true
}

var errBoom = errors.New("boom")

// fixedSource는 늘 같은 값을 내는 rand.Source다. 0이면 jitter가 가장 짧은
// 대기(×0.8)를, math.MaxUint64면 가장 긴 대기(×1.2)를 고른다.
type fixedSource uint64

func (s fixedSource) Uint64() uint64 { return uint64(s) }

// sequenceSource는 정한 값을 순서대로 내고, 다 쓰면 마지막 값을 반복하는
// rand.Source다. jitter를 뽑는 순서마다 다른 값을 줄 때 쓴다.
type sequenceSource struct {
	values []uint64
	next   int
}

func (s *sequenceSource) Uint64() uint64 {
	v := pick(s.values, s.next)
	s.next++
	return v
}
