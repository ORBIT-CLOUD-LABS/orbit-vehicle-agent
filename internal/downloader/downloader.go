// Package downloader는 CDN에서 펌웨어 이미지를 로컬 디스크로 스트리밍해 받고,
// 설치기가 쓸 수 있게 하기 전에 크기와 SHA-256 체크섬을 검증한다.
package downloader

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrManifestExpired는 CDN이 서명된 다운로드 URL을 거부했을 때 반환된다
// (DOWNLOAD-REQ-001: HTTP 403 서명 불일치, 410 URL 만료).
// 호출자는 매니페스트를 새로 받아 다운로드를 다시 시도해야 한다. 다운로드
// 실패로 보지 않는다.
var ErrManifestExpired = errors.New("cdn rejected download url: request a new manifest")

// ErrIdleTimeout은 응답 본문이 WithIdleTimeout으로 정한 시간 동안 1바이트도
// 오지 않아 다운로드를 끊었을 때 반환된다. 상대가 연결을 닫지 못하고 사라진
// 경우이므로 호출자는 다른 Edge로 넘어갈 수 있다.
var ErrIdleTimeout = errors.New("download body idle timeout")

// FailureReason은 다운로드 실패의 종류다. 업데이트 결과를 보고하는 호출자
// (예: 에이전트 상태 머신)가 자기 실패 사유로 변환해 쓴다. 이 패키지는 그
// 사유 정의에 직접 의존하지 않는다.
type FailureReason string

const (
	FailureDownloadFailed FailureReason = "DOWNLOAD_FAILED"
	FailureHashMismatch   FailureReason = "HASH_MISMATCH"
)

// Error는 다운로드 실패를 FailureReason과 함께 감싼다.
type Error struct {
	Reason FailureReason
	Err    error
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Reason, e.Err)
}

func (e *Error) Unwrap() error {
	return e.Err
}

// HTTPError는 CDN이 반환한 실패 응답의 HTTP 상태 코드를 담는다.
type HTTPError struct {
	StatusCode int
	cause      error
}

func (e *HTTPError) Error() string {
	message := fmt.Sprintf("cdn returned http %d", e.StatusCode)
	if e.cause != nil {
		return message + ": " + e.cause.Error()
	}
	return message
}

func (e *HTTPError) Unwrap() error {
	return e.cause
}

// Result는 다운로드와 검증을 마친 펌웨어 이미지 정보다.
type Result struct {
	Path   string
	Size   int64
	SHA256 string
}

// Downloader는 서명된 CDN URL에서 펌웨어 이미지를 DataDir/downloads로 스트리밍해 받는다.
type Downloader struct {
	httpClient  *http.Client
	dataDir     string
	idleTimeout time.Duration
}

// Option은 Downloader의 선택 설정이다.
type Option func(*Downloader)

// WithIdleTimeout은 응답 본문이 d 동안 1바이트도 오지 않으면 그 요청을 끊게
// 한다. 데이터가 계속 들어오는 동안에는 다운로드 전체 시간을 제한하지 않는다.
// 0 이하면 끊지 않는다.
func WithIdleTimeout(d time.Duration) Option {
	return func(dl *Downloader) {
		dl.idleTimeout = d
	}
}

// New는 받은 이미지를 dataDir 아래에 저장하는 Downloader를 만든다.
// httpClient가 nil이면 http.DefaultClient를 쓴다.
func New(dataDir string, httpClient *http.Client, opts ...Option) *Downloader {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	d := &Downloader{httpClient: httpClient, dataDir: dataDir}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// Path는 campaignID의 다운로드가 완료되면 저장되는(또는 저장될) 로컬 경로를
// 반환한다. 재시작 후 복구하는 호출자가 Download가 이미 다 받아 둔 펌웨어를
// 다시 받지 않고 찾을 때 쓴다.
func (d *Downloader) Path(campaignID int64) string {
	return filepath.Join(d.downloadsDir(), strconv.FormatInt(campaignID, 10)+".bin")
}

// Clear는 DataDir/downloads 아래에 받아 둔 펌웨어와 남은 임시 파일을 모두
// 지운다. 설치가 끝나 다운로드 파일이 더 필요 없을 때 호출한다. 디렉터리가
// 없으면 아무것도 하지 않는다. 다음 Download는 디렉터리를 다시 만든다.
func (d *Downloader) Clear(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.RemoveAll(d.downloadsDir()); err != nil {
		return fmt.Errorf("remove downloads dir: %w", err)
	}
	return nil
}

func (d *Downloader) downloadsDir() string {
	return filepath.Join(d.dataDir, "downloads")
}

// Download는 downloadURL을 받아 파일 전체를 메모리에 올리지 않고
// <dataDir>/downloads/<campaignID>.bin에 쓴 뒤, 쓴 크기를 fileSize와,
// SHA-256 다이제스트를 expectedSHA256(hex)과 비교해 검증한다.
//
// 실패한 HTTP 응답은 errors.As로 *HTTPError를 확인할 수 있다. 403/410
// 응답은 errors.Is로 ErrManifestExpired도 확인할 수 있다. 다른 HTTP 응답
// 오류와 연결 오류, 크기 및 해시 불일치는 FailureReason을 담은 *Error로
// 반환한다. 연결 오류와 타임아웃의 원본 오류는 래핑 체인에 남는다.
// WithIdleTimeout으로 본문을 끊었으면 errors.Is로 ErrIdleTimeout을 확인할 수 있다.
func (d *Downloader) Download(ctx context.Context, campaignID int64, downloadURL string, fileSize int64, expectedSHA256 string) (Result, error) {
	if campaignID <= 0 {
		return Result{}, fmt.Errorf("campaign id %d: must be positive", campaignID)
	}

	// 유휴 타임아웃은 이 요청만 끊어야 한다. ctx를 취소하면 호출자가 다운로드
	// 전체가 중단된 것으로 보기 때문이다.
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return Result{}, fmt.Errorf("build download request: %w", err)
	}

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return Result{}, &Error{Reason: FailureDownloadFailed, Err: fmt.Errorf("call cdn: %w", err)}
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden, http.StatusGone:
		return Result{}, &HTTPError{StatusCode: resp.StatusCode, cause: ErrManifestExpired}
	default:
		return Result{}, &Error{Reason: FailureDownloadFailed, Err: &HTTPError{StatusCode: resp.StatusCode}}
	}

	path := d.Path(campaignID)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return Result{}, fmt.Errorf("create downloads dir: %w", err)
	}

	// fileSize보다 1바이트만 더 읽는다. 크기 초과는 판정하되 초과분을 전부
	// 디스크에 쓰지 않기 위해서다.
	var body io.Reader = io.LimitReader(resp.Body, fileSize+1)
	if d.idleTimeout > 0 {
		timer := time.AfterFunc(d.idleTimeout, func() { cancel(ErrIdleTimeout) })
		defer timer.Stop()
		body = &idleTimeoutReader{r: body, timer: timer, timeout: d.idleTimeout}
	}

	tmpPath := path + ".tmp"

	written, actualSHA256, err := writeAndHash(tmpPath, body)
	if err != nil {
		os.Remove(tmpPath)
		// 유휴 타임아웃으로 끊긴 읽기는 context.Canceled로 끝난다. 호출자가
		// 종료 신호로 오해하지 않도록 원래 에러 대신 ErrIdleTimeout을 담는다.
		if errors.Is(context.Cause(reqCtx), ErrIdleTimeout) {
			err = ErrIdleTimeout
		}
		return Result{}, &Error{Reason: FailureDownloadFailed, Err: fmt.Errorf("stream download body: %w", err)}
	}

	if written != fileSize {
		os.Remove(tmpPath)
		return Result{}, &Error{Reason: FailureDownloadFailed, Err: fmt.Errorf("downloaded size %d does not match expected %d", written, fileSize)}
	}

	if !strings.EqualFold(actualSHA256, expectedSHA256) {
		os.Remove(tmpPath)
		return Result{}, &Error{Reason: FailureHashMismatch, Err: fmt.Errorf("sha256 %s does not match expected %s", actualSHA256, expectedSHA256)}
	}

	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return Result{}, fmt.Errorf("rename downloaded file: %w", err)
	}

	return Result{Path: path, Size: written, SHA256: actualSHA256}, nil
}

// idleTimeoutReader는 데이터를 읽을 때마다 timer를 timeout으로 다시 시작한다.
// timer가 끝나면 요청을 취소하므로, 막혀 있던 Read도 에러로 돌아온다.
type idleTimeoutReader struct {
	r       io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	return n, err
}

// writeAndHash는 src를 tmpPath에 새 파일로 스트리밍해 쓰면서 SHA-256
// 다이제스트를 계산한다. 메모리에는 버퍼 하나 분량만 둔다.
func writeAndHash(tmpPath string, src io.Reader) (written int64, sha256Hex string, err error) {
	file, err := os.Create(tmpPath)
	if err != nil {
		return 0, "", fmt.Errorf("create temp download file: %w", err)
	}

	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, hasher), src)
	closeErr := file.Close()

	if copyErr != nil {
		return written, "", copyErr
	}
	if closeErr != nil {
		return written, "", fmt.Errorf("close temp download file: %w", closeErr)
	}

	return written, hex.EncodeToString(hasher.Sum(nil)), nil
}
