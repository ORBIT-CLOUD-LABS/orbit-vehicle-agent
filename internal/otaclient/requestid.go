package otaclient

import "context"

// requestIDHeader는 OTA 서버가 요청 ID로 이어 쓰는 헤더다. 서버는 이 값을
// 자기 로그의 requestId로 남기므로 차량 로그와 서버 로그를 같은 값으로 찾을 수
// 있다 (orbit-server#230).
const requestIDHeader = "X-Request-Id"

type requestIDKey struct{}

// WithRequestID는 이 ctx로 보내는 OTA 서버 요청에 실을 요청 ID를 담은 ctx를
// 반환한다. 서버는 [A-Za-z0-9._-]{1,64} 형식만 받고, 그 밖의 값은 버리고 새로
// 만든다.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// RequestID는 WithRequestID로 ctx에 담은 요청 ID를 반환한다.
func RequestID(ctx context.Context) (string, bool) {
	requestID, ok := ctx.Value(requestIDKey{}).(string)
	return requestID, ok && requestID != ""
}
