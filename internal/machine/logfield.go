package machine

import "go.uber.org/zap"

// optionalString은 값이 있을 때만 남기는 문자열 로그 필드다. 빈 값을 ""로
// 남기지 않고 필드를 빼서, edgeId처럼 없을 수 있는 값을 jq 등으로 거를 때
// 빈 문자열과 섞이지 않게 한다.
func optionalString(key, value string) zap.Field {
	if value == "" {
		return zap.Skip()
	}
	return zap.String(key, value)
}
