package machine

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
)

const defaultRetryBackoffMax = 5 * time.Minute

type retryBackoff struct {
	failures int
	next     time.Time
}

// downloadRetry는 한 캠페인의 다운로드 연속 실패다. 캠페인이 바뀌면 새로 센다.
type downloadRetry struct {
	retryBackoff
	campaignID int64
}

// WithRetryBackoffMax는 OTA 요청이나 펌웨어 다운로드 실패 뒤 대기 시간의 상한을 정한다.
// 기본 요청 간격이 더 길면 그 간격을 상한으로 쓴다. 0 이하는 기본값(5분)을 사용한다.
// Retry-After를 따를 때는 jitter를 더해 상한을 최대 20% 넘을 수 있다.
func WithRetryBackoffMax(limit time.Duration) Option {
	return func(m *Machine) {
		if limit > 0 {
			m.retryBackoffMax = limit
		}
	}
}

func (m *Machine) checkInRetryWait() time.Duration {
	return max(0, time.Until(m.checkInRetry.next))
}

func (m *Machine) retryCheckIn(message string, err error) time.Duration {
	if !isRetryableCheckIn(err) {
		m.checkInRetry = retryBackoff{}
		m.logger.Warn(message, stepCheckIn.field(), zap.Error(err))
		return m.jittered(m.checkInInterval)
	}
	return m.scheduleRetry(&m.checkInRetry, m.checkInInterval, stepCheckIn, message, err)
}

func (m *Machine) retryManifest(ctx context.Context, base time.Duration, message string, err error) {
	if ctx.Err() == nil {
		m.scheduleRetry(&m.manifestRetry, base, stepManifest, message, err)
	}
}

// retryDownload는 campaignID의 다운로드 실패를 세고 다음 시도 시각을 늦춘다.
// 종료 신호로 끊긴 다운로드는 실패로 세지 않는다.
func (m *Machine) retryDownload(ctx context.Context, campaignID int64, base time.Duration, err error) {
	if ctx.Err() != nil {
		return
	}
	m.downloadRetry.campaignID = campaignID
	m.scheduleRetry(&m.downloadRetry.retryBackoff, base, stepDownload, "download failed, retrying after backoff", err)
}

// resetDownloadRetry는 연속 실패를 지우고, 그 실패 뒤 이어받으려고 남긴 부분
// 파일도 지운다. 캠페인이 바뀌거나 차량이 대상에서 빠졌을 때 쓴다.
func (m *Machine) resetDownloadRetry(ctx context.Context) {
	if m.downloadRetry.failures == 0 {
		return
	}
	m.downloadRetry = downloadRetry{}
	m.clearDownloads(ctx)
}

// canStartUpdate는 매니페스트와 다운로드의 재시도 대기가 모두 끝났는지 반환한다.
func (m *Machine) canStartUpdate() bool {
	now := time.Now()
	return !now.Before(m.manifestRetry.next) && !now.Before(m.downloadRetry.next)
}

func (m *Machine) scheduleRetry(retry *retryBackoff, base time.Duration, at step, message string, err error) time.Duration {
	retry.failures++
	var retryAfter time.Duration
	var apiErr *otaclient.APIError
	if errors.As(err, &apiErr) {
		retryAfter = apiErr.RetryAfter
	}
	wait := m.retryDelay(base, retry.failures, retryAfter)
	retry.next = time.Now().Add(wait)
	m.logger.Warn(message, at.field(), zap.Error(err),
		zap.Int("consecutive_failures", retry.failures), zap.Duration("next_wait", wait),
	)
	return wait
}

func (m *Machine) retryDelay(base time.Duration, failures int, retryAfter time.Duration) time.Duration {
	return m.retryDelayWithin(base, max(m.retryBackoffMax, base), failures, retryAfter)
}

func (m *Machine) retryDelayWithin(base, limit time.Duration, failures int, retryAfter time.Duration) time.Duration {
	floor := min(retryAfter, limit)
	delay := max(exponentialWait(base, limit, failures), floor)
	// Retry-After보다 일찍 재시도하지 않으면서 같은 값을 받은 차량들도 흩어지도록,
	// Retry-After 위로는 상한을 넘더라도 jitter 폭을 남긴다.
	low := max(float64(floor), float64(delay)*(1-checkInJitter))
	ceiling := max(float64(limit), float64(floor)*(1+checkInJitter))
	high := min(ceiling, float64(delay)*(1+checkInJitter))
	m.rngMu.Lock()
	wait := low + (high-low)*m.rng.Float64()
	m.rngMu.Unlock()
	if wait >= math.MaxInt64 {
		return math.MaxInt64
	}
	return time.Duration(wait)
}

func exponentialWait(base, limit time.Duration, failures int) time.Duration {
	if base <= 0 || failures <= 0 {
		return 0
	}
	wait := min(base, limit)
	for i := 1; i < failures && wait < limit; i++ {
		if wait > limit/2 {
			return limit
		}
		wait *= 2
	}
	return wait
}

func isRetryableCheckIn(err error) bool {
	var apiErr *otaclient.APIError
	if errors.As(err, &apiErr) {
		return isRetryableOTAStatus(apiErr.StatusCode)
	}
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

func isRetryableOTAStatus(status int) bool {
	return status == http.StatusTooManyRequests || (status >= http.StatusInternalServerError && status < 600)
}
