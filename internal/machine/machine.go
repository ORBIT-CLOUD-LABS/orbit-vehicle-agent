// Package machine은 차량 에이전트의 체크인·업데이트 상태 머신을 구현한다
// (orbit 레포 docs/flow.md §3, §4). 한 번 등록한 뒤 주기적으로 체크인하고,
// 캠페인 대상이 되면 매니페스트를 받아 펌웨어를 다운로드·검증·설치한 뒤
// 다음 체크인에서 결과를 보고한다.
package machine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	mathrand "math/rand/v2"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/downloader"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/installer"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/location"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/state"
)

// defaultCheckInInterval은 WithCheckInInterval을 주지 않았을 때, 서버가 쓸 수
// 있는 nextCheckInSeconds를 주지 않거나 체크인 호출이 실패하면 쓰는 간격이다
// (VEHICLE-REQ-001. flow.md의 예시 응답이 30을 쓴다).
const defaultCheckInInterval = 30 * time.Second

// OTAClient는 상태 머신이 호출하는 otaclient.Client의 메서드 집합이다.
type OTAClient interface {
	Register(ctx context.Context, enrollmentKey string, req otaclient.RegisterRequest) (otaclient.RegisterResponse, error)
	CheckIn(ctx context.Context, vehicleID, vehicleToken string, req otaclient.CheckInRequest) (otaclient.CheckInResponse, error)
	GetManifest(ctx context.Context, vehicleID string, campaignID int64, vehicleToken string) (otaclient.Manifest, error)
}

// Locator는 주어진 시각에 보고할 차량 위치를 제공한다.
type Locator interface {
	Locate(now time.Time) (location.Coordinates, bool)
}

// Downloader는 상태 머신이 호출하는 downloader.Downloader의 메서드 집합이다.
type Downloader interface {
	Download(ctx context.Context, campaignID int64, downloadURL string, fileSize int64, expectedSHA256 string) (downloader.Result, error)
	Path(campaignID int64) string
	Clear(ctx context.Context) error
}

// Installer는 상태 머신이 호출하는 installer.Installer의 메서드 집합이다.
type Installer interface {
	Install(ctx context.Context, sourcePath string) (installer.Result, error)
}

// StateStore는 상태 머신이 호출하는 state.Store의 메서드 집합이다.
type StateStore interface {
	Load(ctx context.Context, initialVersion string) (state.Snapshot, error)
	Save(ctx context.Context, snap state.Snapshot) error
}

// VehicleIdentity는 등록할 때마다 보내는 차량의 고정 식별 정보다
// (VEHICLE-REQ-002).
type VehicleIdentity struct {
	VehicleID string
	Model     string
	HWVersion string
	Region    string
	Factory   string
}

// Machine은 차량 에이전트의 등록·체크인·업데이트 루프를 실행한다. 공개된
// 상태가 없으며 호출자는 Run으로만 구동한다.
type Machine struct {
	ota        OTAClient
	downloader Downloader
	installer  Installer
	store      StateStore
	verifier   SignatureVerifier
	logger     *zap.Logger

	identity      VehicleIdentity
	enrollmentKey string

	checkInInterval time.Duration
	retryBackoffMax time.Duration

	registrationRetryInitial time.Duration
	registrationRetryMax     time.Duration

	// 체크인 재시도 상태는 메인 루프와 업데이트 중 체크인이 번갈아 쓴다.
	// withCheckInsDuringUpdate가 체크인 goroutine을 기다린 뒤 제어를 돌려준다.
	checkInRetry  retryBackoff
	manifestRetry retryBackoff
	downloadRetry downloadRetry
	locator       Locator
	// skipCheckInsDuringUpdate는 업데이트 중 체크인을 끈다. 체크인 순서를 정해
	// 두고 검증하는 테스트만 쓴다 (export_test.go).
	skipCheckInsDuringUpdate bool

	// tokenMu는 vehicleToken을 보호한다. 업데이트 중 체크인과 업데이트가 서로
	// 다른 goroutine에서 토큰을 읽고 401이면 다시 등록한다.
	tokenMu      sync.Mutex
	vehicleToken string

	// progressMu는 progress를 보호한다. 업데이트 goroutine이 상태를 저장할 때
	// 바꾸고, 업데이트 중 체크인 goroutine이 체크인마다 읽는다.
	progressMu sync.Mutex
	progress   updateProgress

	// rngMu는 rng를 보호한다. 메인 루프와 업데이트 중 체크인 goroutine이 다음
	// 체크인까지 기다릴 시간을 정할 때 함께 쓴다.
	rngMu sync.Mutex
	rng   *mathrand.Rand

	// snap은 마지막으로 저장한 상태다. 바꿀 때는 setSnap을 쓴다.
	snap                 state.Snapshot
	loggedSignatureSkips map[int64]struct{}
}

// Option은 Machine 설정을 바꾼다.
type Option func(*Machine)

// WithCheckInInterval은 서버가 쓸 수 있는 nextCheckInSeconds를 주지 않거나
// 체크인 호출이 실패했을 때 쓸 간격을 정한다 (CHECKIN_INTERVAL).
func WithCheckInInterval(d time.Duration) Option {
	return func(m *Machine) {
		m.checkInInterval = d
	}
}

// WithLocator는 체크인에서 사용할 위치 공급자를 지정한다.
func WithLocator(locator Locator) Option {
	return func(m *Machine) {
		m.locator = locator
	}
}

// New는 Machine을 만든다. identity와 enrollmentKey는 (재)등록에 쓰고, 등록으로
// 받은 차량 토큰은 메모리에만 두며 저장하지 않는다. logger가 nil이면 아무것도
// 하지 않는 로거를 쓴다.
func New(ota OTAClient, dl Downloader, inst Installer, store StateStore, verifier SignatureVerifier, logger *zap.Logger, identity VehicleIdentity, enrollmentKey string, opts ...Option) *Machine {
	if logger == nil {
		logger = zap.NewNop()
	}
	m := &Machine{
		ota:             ota,
		downloader:      dl,
		installer:       inst,
		store:           store,
		verifier:        verifier,
		logger:          logger,
		identity:        identity,
		enrollmentKey:   enrollmentKey,
		checkInInterval: defaultCheckInInterval,
		retryBackoffMax: defaultRetryBackoffMax,
		rng:             newRand(),

		registrationRetryInitial: defaultRegistrationRetryInitial,
		registrationRetryMax:     defaultRegistrationRetryMax,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Run은 저장된 상태를 읽고 차량을 등록한 뒤, 재시작으로 중단된 업데이트를
// 이어서 하고, ctx가 취소될 때까지 체크인을 반복한다. initialVersion은 아직
// 저장된 상태가 없는 첫 실행의 버전이다.
//
// Run은 일시적인 시작 등록 실패를 재시도한다. 상태를 읽지 못하거나 등록 키가
// 틀리는 등 시작을 계속할 수 없으면 에러를 반환한다. 루프가 돌기
// 시작한 뒤에는 한 주기 안의 실패를 반환하지 않고 로그로 남긴 뒤 다음
// 체크인에서 재시도한다. 이슈 #12에서 정한 재시도 정책("이번 시도 실패 →
// 다음 주기에 재시도")을 따른다.
func (m *Machine) Run(ctx context.Context, initialVersion string) error {
	snap, err := m.store.Load(ctx, initialVersion)
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}
	m.setSnap(snap)
	m.loggedSignatureSkips = make(map[int64]struct{})
	m.checkInRetry = retryBackoff{}
	m.manifestRetry = retryBackoff{}
	m.downloadRetry = downloadRetry{}

	if err := m.registerAtStartup(ctx, m.snap.CurrentVersion); err != nil {
		return fmt.Errorf("register vehicle: %w", err)
	}

	m.resume(ctx)

	for wait := m.checkInRetryWait(); ; wait = m.tick(ctx) {
		if wait > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// resume은 디스크에서 읽은 상태를 보고, 재시작으로 중단된 업데이트를 이어서
// 한다. 이어서 하는 동안에는 체크인 주기(checkInInterval)마다 체크인한다.
// IDLE이면 IDLE을 저장한 뒤 정리하기 전에 멈춰 남은 다운로드 파일을 지운다.
func (m *Machine) resume(ctx context.Context) {
	switch m.snap.Status {
	case state.StatusIdle:
		m.clearDownloads(ctx)
	case state.StatusDownloading:
		campaignID := m.snap.PendingUpdate.CampaignID
		m.withCheckInsDuringUpdate(ctx, m.checkInInterval, func(ctx context.Context) {
			m.performUpdate(ctx, campaignID, m.checkInInterval)
		})
	case state.StatusInstalling:
		m.withCheckInsDuringUpdate(ctx, m.checkInInterval, m.resumeInstall)
	}
}

// tick은 체크인 한 주기를 실행한다. 현재 버전과 보고할 결과를 보내고, 업데이트
// 대상이면 다음 tick 전에 업데이트를 수행한다. 업데이트하는 동안에는 따로
// 체크인을 이어 간다. jitter를 적용한 다음 대기 시간을 반환한다.
//
// tick은 업데이트 밖에서 체크인하므로 진행 상태는 늘 IDLE로 보낸다. 일시적
// 실패로 DOWNLOADING이 저장된 채 멈췄어도 지금 업데이트하는 것은 아니다.
func (m *Machine) tick(ctx context.Context) time.Duration {
	resp, requestID, err := m.checkIn(ctx, m.snap.CurrentVersion, m.snap.LastUpdate, updateProgress{status: state.StatusIdle})
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		return m.retryCheckIn("check-in failed, retrying next cycle", err)
	}
	m.checkInRetry = retryBackoff{}

	if reported := m.snap.LastUpdate; reported != nil {
		cleared := m.snap
		cleared.LastUpdate = nil
		if m.save(ctx, cleared) {
			m.logger.Info("update result reported",
				stepReport.field(),
				zap.Int64("campaignId", reported.CampaignID),
				zap.String("requestId", requestID),
			)
		}
	}

	next := m.nextCheckIn(resp)
	if !resp.UpdateTarget {
		m.manifestRetry = retryBackoff{}
	}
	if !resp.UpdateTarget || resp.CampaignID != m.downloadRetry.campaignID {
		m.resetDownloadRetry(ctx)
	}
	if resp.UpdateTarget && m.canStartUpdate() {
		m.withCheckInsDuringUpdate(ctx, next, func(ctx context.Context) {
			m.performUpdate(ctx, resp.CampaignID, next)
		})
	}
	return max(m.jittered(next), m.checkInRetryWait())
}

// nextCheckIn은 체크인 응답에서 다음 체크인까지 기다릴 시간을 정한다. 서버가
// 쓸 수 있는 nextCheckInSeconds를 주지 않으면 checkInInterval을 쓴다.
func (m *Machine) nextCheckIn(resp otaclient.CheckInResponse) time.Duration {
	if resp.NextCheckInSeconds <= 0 {
		return m.checkInInterval
	}
	return time.Duration(resp.NextCheckInSeconds) * time.Second
}

// performUpdate는 campaignID의 매니페스트를 받아 펌웨어를 다운로드·검증하고
// 설치한다. DOWNLOADING/INSTALLING 전이는 해당 동작 전에 먼저 저장한다
// (이슈 #12: "상태 전이는 다음 상태를 먼저 저장한 뒤 동작합니다"). 도중의
// 실패는 결과로 기록하고 IDLE로 돌아간다. 다운로드 실패가
// 이어지면 다음 시도까지 대기를 늘린다. 매니페스트의 일시적 실패는 상태를 바꾸지
// 않아 매니페스트 대기 시간이 지난 뒤 다음 체크인 주기에 다시 시도한다.
func (m *Machine) performUpdate(ctx context.Context, campaignID int64, retryBase time.Duration) {
	if rejection, rejected := m.snap.SignatureRejections[campaignID]; rejected &&
		(rejection.MissingKeyID == "" || !m.verifier.HasKey(rejection.MissingKeyID)) {
		if _, logged := m.loggedSignatureSkips[campaignID]; !logged {
			m.logger.Info("skipping campaign after firmware signature rejection",
				stepVerify.field(),
				zap.Int64("campaignId", campaignID),
				zap.String("failureReason", string(state.FailureSignatureInvalid)),
				zap.String("missingKeyId", rejection.MissingKeyID),
			)
			m.loggedSignatureSkips[campaignID] = struct{}{}
		}
		return
	}
	manifest, outcome, err := m.fetchManifest(ctx, campaignID)
	switch outcome {
	case manifestNotTarget:
		m.backToIdle(ctx)
		return
	case manifestError:
		m.retryManifest(ctx, retryBase, "fetch manifest failed, retrying next cycle", err)
		return
	}

	downloading := m.snap
	downloading.Status = state.StatusDownloading
	downloading.PendingUpdate = &state.PendingUpdate{CampaignID: manifest.CampaignID, TargetVersion: manifest.TargetVersion}
	if !m.save(ctx, downloading) {
		return
	}

	result, dlErr := m.downloadWithManifestRetry(ctx, &manifest)
	if dlErr != nil {
		if errors.Is(dlErr, errAbortManifestNotTarget) {
			m.backToIdle(ctx)
			return
		}
		if errors.Is(dlErr, errAbortManifestError) {
			m.retryManifest(ctx, retryBase, "refresh manifest failed, retrying next cycle", dlErr)
			return
		}
		m.recordDownloadFailure(ctx, manifest.CampaignID, result.edgeID, dlErr)
		m.retryDownload(ctx, manifest.CampaignID, retryBase, dlErr)
		return
	}
	m.downloadRetry = downloadRetry{}

	pending := &state.PendingUpdate{
		CampaignID:    manifest.CampaignID,
		TargetVersion: manifest.TargetVersion,
		EdgeID:        result.edgeID,
		Verification: &state.FirmwareVerification{
			Size:      result.Size,
			SHA256:    result.SHA256,
			Signature: manifest.Signature,
			KeyID:     manifest.KeyID,
		},
	}
	if !m.verifySignature(ctx, pending, result.Size, result.SHA256) {
		return
	}
	if !m.canInstallVersion(ctx, pending) {
		return
	}
	installing := m.snap
	installing.Status = state.StatusInstalling
	installing.PendingUpdate = pending
	if _, rejected := installing.SignatureRejections[campaignID]; rejected {
		installing.SignatureRejections = maps.Clone(installing.SignatureRejections)
		delete(installing.SignatureRejections, campaignID)
	}
	if !m.save(ctx, installing) {
		return
	}

	m.finishInstall(ctx, pending, result.Path)
}

// finishInstall은 설치하고 결과를 저장한다. 종료 신호로 ctx가 취소돼 설치기가
// 컨텍스트 에러로 멈추면 실패로 기록하지 않고 INSTALLING을 남겨, 다시 켤 때
// resumeInstall이 재검증한 뒤 이어서 설치하게 한다. 취소된 ctx로는 저장소도
// 저장하지 않지만, 실패 기록을 시도해 저장 실패 경고를 남기지 않도록 여기서 멈춘다.
func (m *Machine) finishInstall(ctx context.Context, pending *state.PendingUpdate, sourcePath string) {
	_, err := m.installer.Install(ctx, sourcePath)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if err != nil {
		reason, detail := classifyInstallFailure(err)
		m.recordFailure(ctx, pending.CampaignID, pending.EdgeID, reason, detail)
		return
	}
	m.recordSuccess(ctx, pending)
}

// manifestOutcome은 매니페스트 조회 결과를 분류해, 호출자가 "더 이상 대상
// 아님"(flow.md ⑤: 404/409/410, 일시 중지 409 CAMPAIGN_PAUSED 포함)과
// 재시도할 만한 일시적 실패를 구분하게 한다.
type manifestOutcome int

const (
	manifestOK manifestOutcome = iota
	manifestNotTarget
	manifestError
)

func (m *Machine) fetchManifest(ctx context.Context, campaignID int64) (otaclient.Manifest, manifestOutcome, error) {
	manifest, requestID, err := m.getManifest(ctx, campaignID)
	if err == nil {
		m.manifestRetry = retryBackoff{}
		m.logManifest(manifest, requestID)
		return manifest, manifestOK, nil
	}

	var apiErr *otaclient.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case otaclient.CodeCampaignNotFound, otaclient.CodeNotUpdateTarget, otaclient.CodeCampaignInactive, otaclient.CodeCampaignPaused:
			m.manifestRetry = retryBackoff{}
			return otaclient.Manifest{}, manifestNotTarget, nil
		}
	}
	return otaclient.Manifest{}, manifestError, err
}

// logManifest는 서버가 내려 준 매니페스트를 남긴다. 서버의 매니페스트 발급
// 로그와 같은 요청 ID로 이어 보고, 어느 Edge를 배정받았는지 알 수 있게 한다.
func (m *Machine) logManifest(manifest otaclient.Manifest, requestID string) {
	var edgeID string
	if manifest.Edge != nil {
		edgeID = manifest.Edge.EdgeID
	}
	m.logger.Info("manifest received",
		stepManifest.field(),
		zap.Int64("campaignId", manifest.CampaignID),
		zap.String("targetVersion", manifest.TargetVersion),
		zap.Int64("fileSize", manifest.FileSize),
		optionalString("edgeId", edgeID),
		zap.Int("fallbackEdgeCount", len(manifest.FallbackURLs)),
		zap.String("requestId", requestID),
	)
}

// recordFailure는 실패한 업데이트 결과를 저장하고 IDLE로 돌아가, 다음
// 체크인에서 실패를 보고할 수 있게 한다.
func (m *Machine) recordFailure(ctx context.Context, campaignID int64, edgeID string, reason state.FailureReason, detail string) {
	m.save(ctx, m.failedUpdate(campaignID, edgeID, reason, detail))
}

// recordDownloadFailure는 다운로드 실패를 저장하고 IDLE로 돌아간다. 다음 시도에서
// 이어받을 수 있으면 부분 파일을 남긴다. 범위 응답이 틀린 서버에 같은 부분 파일로
// 다시 요청하면 계속 실패하므로, 이때는 해시 불일치처럼 지우고 처음부터 받게 한다.
func (m *Machine) recordDownloadFailure(ctx context.Context, campaignID int64, edgeID string, err error) {
	reason := downloadFailureReason(err)
	if reason != state.FailureDownloadFailed || errors.Is(err, downloader.ErrInvalidContentRange) {
		m.recordFailure(ctx, campaignID, edgeID, reason, err.Error())
		return
	}
	m.persist(ctx, m.failedUpdate(campaignID, edgeID, reason, err.Error()))
}

func (m *Machine) failedUpdate(campaignID int64, edgeID string, reason state.FailureReason, detail string) state.Snapshot {
	next := m.snap
	next.Status = state.StatusIdle
	next.PendingUpdate = nil
	next.LastUpdate = &state.LastUpdate{
		CampaignID:    campaignID,
		Result:        state.ResultFailed,
		FailureReason: reason,
		FailureDetail: detail,
		EdgeID:        edgeID,
		FinishedAt:    time.Now(),
	}
	return next
}

// recordSuccess는 성공한 업데이트 결과를 저장하고 새 버전의 IDLE로 돌아가,
// 다음 체크인에서 성공을 보고할 수 있게 한다.
func (m *Machine) recordSuccess(ctx context.Context, pending *state.PendingUpdate) {
	next := m.snap
	next.Status = state.StatusIdle
	next.CurrentVersion = pending.TargetVersion
	next.PendingUpdate = nil
	next.LastUpdate = &state.LastUpdate{
		CampaignID: pending.CampaignID,
		Result:     state.ResultSucceeded,
		EdgeID:     pending.EdgeID,
		FinishedAt: time.Now(),
	}
	m.save(ctx, next)
}

// backToIdle은 결과를 기록하지 않고 진행 중인 업데이트를 지운다. 차량이 지금
// 대상이 아닌 경우에 쓴다 (flow.md ⑤: 404/409/410은 실패 결과 없이 바로
// IDLE). 일시 중지(409 CAMPAIGN_PAUSED)도 여기로 오며, 재개되면 같은 캠페인이
// 다시 대상이 된다.
func (m *Machine) backToIdle(ctx context.Context) {
	next := m.snap
	next.Status = state.StatusIdle
	next.PendingUpdate = nil
	m.save(ctx, next)
	m.resetDownloadRetry(ctx)
}

// save는 snap을 persist로 저장하고, 업데이트가 끝나 IDLE로 돌아가는 저장에
// 성공하면 다운로드 파일을 지운다.
func (m *Machine) save(ctx context.Context, snap state.Snapshot) bool {
	prev := m.snap
	if !m.persist(ctx, snap) {
		return false
	}
	if prev.Status != state.StatusIdle && snap.Status == state.StatusIdle {
		m.clearDownloads(ctx)
	}
	return true
}

// persist는 snap을 저장하고, 성공했을 때만 머신의 현재 스냅샷으로 삼는다.
// 실패하면 로그를 남기고 현재 스냅샷을 그대로 둔다. 그래서 호출자가 진행하던
// 전이는 버려지고, 다음 주기에 마지막으로 저장된 상태부터 다시 시도한다.
// 다운로드 파일은 건드리지 않으므로, 이어받을 파일을 남길 때만 직접 부른다.
func (m *Machine) persist(ctx context.Context, snap state.Snapshot) bool {
	if err := m.store.Save(ctx, snap); err != nil {
		m.logger.Warn("persist state failed, retrying next cycle", zap.Error(err))
		return false
	}
	prev := m.snap
	m.setSnap(snap)
	m.logTransition(prev, snap)
	return true
}

// setSnap은 snap을 머신의 현재 스냅샷으로 삼고, 업데이트 중 체크인 goroutine이
// 읽을 진행 상태도 함께 바꾼다. m.snap을 쓰므로 Run을 도는 goroutine에서만
// 부른다.
func (m *Machine) setSnap(snap state.Snapshot) {
	m.snap = snap

	progress := updateProgress{status: snap.Status}
	if snap.Status != state.StatusIdle && snap.PendingUpdate != nil {
		progress.campaignID = snap.PendingUpdate.CampaignID
	}
	m.progressMu.Lock()
	m.progress = progress
	m.progressMu.Unlock()
}

// clearDownloads는 다운로드 파일을 지워 차량에 설치된 펌웨어 하나만 남긴다.
// 다 받은 파일은 INSTALLING에서 재개할 때만 다시 읽고, 받다 만 파일은 같은
// 캠페인을 이어받을 때만 쓴다. 그래서 이어받을 파일이 아니면 IDLE이 저장된 뒤에
// 지우고, 이어받을 파일은 필요 없어질 때 resetDownloadRetry가 지운다. IDLE을 저장하기 전에
// 지우면, 저장에 실패해 INSTALLING에서 재개할 때 다시 검증할 파일이 없다.
// 지우지 못해도 상태에는 영향이 없으므로 로그만 남긴다.
func (m *Machine) clearDownloads(ctx context.Context) {
	if err := m.downloader.Clear(ctx); err != nil {
		m.logger.Warn("remove downloaded firmware failed", zap.Error(err))
	}
}

// logTransition은 저장된 상태가 바뀐 지점을 Info 로그 한 줄로 남긴다. 상태
// 파일만으로는 언제 무엇이 바뀌었는지 알 수 없어서, 부하 시험에서 차량
// 흐름(다운로드 시작, 설치, 결과)을 로그로 따라갈 수 있게 한다.
func (m *Machine) logTransition(prev, next state.Snapshot) {
	// 결과가 새로 저장됐으면 그 결과가 정해진 단계다.
	var resultStep step
	finished := next.LastUpdate != nil && next.LastUpdate != prev.LastUpdate
	if finished {
		resultStep = stepOfResult(next.LastUpdate)
	}

	if prev.Status != next.Status {
		// 들어가는 상태의 단계를 남긴다. 결과를 저장하며 IDLE로 돌아가면 결과가
		// 정해진 단계를, 결과 없이 돌아가면(대상 아님, 같은 버전) 남기지 않는다.
		s := resultStep
		switch next.Status {
		case state.StatusDownloading:
			s = stepDownload
		case state.StatusInstalling:
			s = stepInstall
		}
		fields := []zap.Field{
			s.field(),
			zap.String("from", string(prev.Status)),
			zap.String("to", string(next.Status)),
			zap.String("currentVersion", next.CurrentVersion),
		}
		if p := next.PendingUpdate; p != nil {
			fields = append(fields,
				zap.Int64("campaignId", p.CampaignID),
				zap.String("targetVersion", p.TargetVersion),
				optionalString("edgeId", p.EdgeID),
			)
		}
		m.logger.Info("state changed", fields...)
	}
	if finished {
		u := next.LastUpdate
		m.logger.Info("update finished",
			resultStep.field(),
			zap.Int64("campaignId", u.CampaignID),
			zap.String("result", string(u.Result)),
			zap.String("currentVersion", next.CurrentVersion),
			optionalString("failureReason", string(u.FailureReason)),
			optionalString("edgeId", u.EdgeID),
		)
	}
}

// callWithRequestID는 OTA 서버 요청 하나에 쓸 새 요청 ID를 ctx에 담아 call을
// 호출한다. 서버는 이 ID를 자기 로그에 이어 쓰므로, 같은 ID를 차량 로그와 실패
// 에러에 남기면 양쪽 로그를 이어 볼 수 있다. 재시도·재등록도 요청마다 새 ID를
// 쓴다. 전송 실패, 서버 오류 응답, 응답 검사 실패 모두 에러에 ID가 붙는다.
func callWithRequestID(ctx context.Context, call func(context.Context) error) (string, error) {
	requestID := rand.Text()
	if err := call(otaclient.WithRequestID(ctx, requestID)); err != nil {
		return requestID, fmt.Errorf("ota request %s: %w", requestID, err)
	}
	return requestID, nil
}

// register는 currentVersion으로 차량을 등록하고 받은 토큰을 메모리에 둔다.
func (m *Machine) register(ctx context.Context, currentVersion string) error {
	m.tokenMu.Lock()
	defer m.tokenMu.Unlock()
	return m.registerLocked(ctx, currentVersion)
}

// reregister는 staleToken이 아직 현재 토큰일 때만 다시 등록한다. 업데이트 중
// 체크인과 업데이트가 같은 토큰으로 동시에 401을 받으면, 먼저 온 쪽만 등록하고
// 나중 쪽은 그 사이 받은 새 토큰을 쓴다.
func (m *Machine) reregister(ctx context.Context, staleToken, currentVersion string) error {
	m.tokenMu.Lock()
	defer m.tokenMu.Unlock()
	if m.vehicleToken != staleToken {
		return nil
	}
	return m.registerLocked(ctx, currentVersion)
}

// registerLocked는 tokenMu를 잡은 채로 등록한다. 등록이 끝날 때까지 다른
// goroutine이 옛 토큰을 읽지 않게 한다.
func (m *Machine) registerLocked(ctx context.Context, currentVersion string) error {
	var resp otaclient.RegisterResponse
	requestID, err := callWithRequestID(ctx, func(ctx context.Context) error {
		var innerErr error
		resp, innerErr = m.ota.Register(ctx, m.enrollmentKey, otaclient.RegisterRequest{
			VehicleID:      m.identity.VehicleID,
			Model:          m.identity.Model,
			HWVersion:      m.identity.HWVersion,
			Region:         m.identity.Region,
			Factory:        m.identity.Factory,
			CurrentVersion: currentVersion,
		})
		return innerErr
	})
	if err != nil {
		return err
	}
	m.vehicleToken = resp.VehicleToken
	m.logger.Info("vehicle registered",
		stepRegister.field(),
		zap.String("currentVersion", currentVersion),
		zap.String("requestId", requestID),
	)
	return nil
}

// token은 지금 쓸 차량 토큰을 반환한다.
func (m *Machine) token() string {
	m.tokenMu.Lock()
	defer m.tokenMu.Unlock()
	return m.vehicleToken
}

// callWithReregister는 현재 토큰으로 call을 호출하고, CodeUnauthorized로
// 실패하면 currentVersion으로 다시 등록해 새 토큰으로 한 번 더 호출한다
// (flow.md ③: "재시작하거나 체크인에서 401을 받으면 다시 등록한다"). call마다
// 새 요청 ID를 쓰고, 마지막 call의 요청 ID를 반환한다.
func (m *Machine) callWithReregister(ctx context.Context, currentVersion string, call func(ctx context.Context, token string) error) (string, error) {
	token := m.token()
	attempt := func(ctx context.Context) error { return call(ctx, token) }
	requestID, err := callWithRequestID(ctx, attempt)

	var apiErr *otaclient.APIError
	if errors.As(err, &apiErr) && apiErr.Code == otaclient.CodeUnauthorized {
		if regErr := m.reregister(ctx, token, currentVersion); regErr != nil {
			return "", fmt.Errorf("re-register after unauthorized: %w", regErr)
		}
		token = m.token()
		requestID, err = callWithRequestID(ctx, attempt)
	}
	return requestID, err
}

// checkIn은 currentVersion과 lastUpdate, progress와 지금 위치로 체크인하고,
// 응답과 함께 그 요청의 요청 ID를 반환한다. m.snap을 읽지 않으므로 업데이트 중
// 체크인 goroutine에서도 부를 수 있다.
func (m *Machine) checkIn(ctx context.Context, currentVersion string, lastUpdate *state.LastUpdate, progress updateProgress) (otaclient.CheckInResponse, string, error) {
	req := otaclient.CheckInRequest{
		CurrentVersion: currentVersion,
		LastUpdate:     toAPILastUpdate(lastUpdate),
		Status:         string(progress.status),
		CampaignID:     progress.campaignID,
	}
	if m.locator != nil {
		if coordinates, ok := m.locator.Locate(time.Now()); ok {
			req.Location = &otaclient.Location{
				Latitude:  coordinates.Latitude,
				Longitude: coordinates.Longitude,
			}
		}
	}

	var resp otaclient.CheckInResponse
	requestID, err := m.callWithReregister(ctx, currentVersion, func(ctx context.Context, token string) error {
		var innerErr error
		resp, innerErr = m.ota.CheckIn(ctx, m.identity.VehicleID, token, req)
		return innerErr
	})
	return resp, requestID, err
}

// getManifest는 매니페스트를 받고, 응답과 함께 그 요청의 요청 ID를 반환한다.
func (m *Machine) getManifest(ctx context.Context, campaignID int64) (otaclient.Manifest, string, error) {
	var resp otaclient.Manifest
	requestID, err := m.callWithReregister(ctx, m.snap.CurrentVersion, func(ctx context.Context, token string) error {
		var innerErr error
		resp, innerErr = m.ota.GetManifest(ctx, m.identity.VehicleID, campaignID, token)
		return innerErr
	})
	return resp, requestID, err
}

func toAPILastUpdate(last *state.LastUpdate) *otaclient.LastUpdate {
	if last == nil {
		return nil
	}
	return &otaclient.LastUpdate{
		CampaignID:    last.CampaignID,
		Result:        string(last.Result),
		FailureReason: string(last.FailureReason),
		FailureDetail: last.FailureDetail,
		EdgeID:        last.EdgeID,
		FinishedAt:    last.FinishedAt,
	}
}

// classifyInstallFailure는 설치기 실패를 에이전트의 실패 사유(flow.md ④의
// 표)와 사람이 읽을 상세 내용으로 바꾼다.
func classifyInstallFailure(err error) (state.FailureReason, string) {
	return state.FailureInstallFailed, err.Error()
}
