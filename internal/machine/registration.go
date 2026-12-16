package machine

import (
	"context"
	"errors"
	"io"
	"net"
	"time"

	"go.uber.org/zap"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
)

const (
	defaultRegistrationRetryInitial = 5 * time.Second
	defaultRegistrationRetryMax     = time.Minute
)

// WithRegistrationRetry는 시작 등록의 첫 재시도 간격과 최대 대기 시간을 정한다.
// 양수가 아닌 값은 해당 기본값을 사용한다.
func WithRegistrationRetry(initial, limit time.Duration) Option {
	return func(m *Machine) {
		if initial > 0 {
			m.registrationRetryInitial = initial
		}
		if limit > 0 {
			m.registrationRetryMax = limit
		}
	}
}

func (m *Machine) registerAtStartup(ctx context.Context, currentVersion string) error {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := m.register(ctx, currentVersion)
		if canceled := ctx.Err(); canceled != nil {
			return canceled
		}
		if err == nil || !isRetryableRegistration(err) {
			return err
		}

		wait := m.retryDelayWithin(m.registrationRetryInitial, m.registrationRetryMax, attempt, 0)
		m.logger.Warn("startup registration failed, retrying", stepRegister.field(), zap.Error(err),
			zap.Int("retry_attempt", attempt), zap.Duration("next_wait", wait),
		)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func isRetryableRegistration(err error) bool {
	var apiErr *otaclient.APIError
	if errors.As(err, &apiErr) {
		return isRetryableOTAStatus(apiErr.StatusCode)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var dnsErr *net.DNSError
	var opErr *net.OpError
	return errors.As(err, &dnsErr) || errors.As(err, &opErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}
