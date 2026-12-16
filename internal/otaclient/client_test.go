package otaclient_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
)

func writeAPIResponse(t *testing.T, w http.ResponseWriter, statusCode int, code, message string, data any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
		"isSuccess": statusCode < http.StatusBadRequest,
		"code":      code,
		"message":   message,
		"data":      data,
		"error":     nil,
	}))
}

func TestClient_OTAErrorsCarryRetryAfter(t *testing.T) {
	tests := []struct {
		name   string
		header string
		min    time.Duration
		max    time.Duration
	}{
		{name: "초 단위", header: "17", min: 17 * time.Second, max: 17 * time.Second},
		{name: "HTTP 날짜", header: time.Now().UTC().Add(time.Minute).Format(http.TimeFormat), min: 50 * time.Second, max: time.Minute},
		{name: "지난 HTTP 날짜", header: time.Now().UTC().Add(-time.Minute).Format(http.TimeFormat)},
		{name: "잘못된 값", header: "10s"},
		{name: "음수", header: "-10"},
		{name: "범위를 넘는 값", header: "99999999999999999999999999", min: math.MaxInt64, max: math.MaxInt64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", tt.header)
				writeAPIResponse(t, w, http.StatusServiceUnavailable, "UNAVAILABLE", "try later", nil)
			}))
			defer server.Close()
			client := otaclient.New(server.URL, server.Client())

			_, checkInErr := client.CheckIn(context.Background(), "car-1", "token", otaclient.CheckInRequest{})
			_, manifestErr := client.GetManifest(context.Background(), "car-1", 1, "token")
			for _, err := range []error{checkInErr, manifestErr} {
				var apiErr *otaclient.APIError
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
				assert.GreaterOrEqual(t, apiErr.RetryAfter, tt.min)
				assert.LessOrEqual(t, apiErr.RetryAfter, tt.max)
			}
		})
	}
}

func TestClient_CheckInKeepsRetryAfterWhenErrorBodyIsInterrupted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "17")
		w.Header().Set("Content-Length", "32")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "partial")
	}))
	defer server.Close()

	client := otaclient.New(server.URL, server.Client())
	_, err := client.CheckIn(context.Background(), "car-1", "token", otaclient.CheckInRequest{})
	var apiErr *otaclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
	assert.Equal(t, 17*time.Second, apiErr.RetryAfter)
}

// VEHICLE-REQ-002
func TestClient_Register_Success(t *testing.T) {
	tests := []struct {
		code       string
		statusCode int
		message    string
	}{
		{code: "CREATED", statusCode: http.StatusCreated, message: "리소스를 생성했습니다."},
		{code: "OK", statusCode: http.StatusOK, message: "요청에 성공했습니다."},
	}

	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/vehicles/register", r.URL.Path)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "Bearer enroll-key", r.Header.Get("Authorization"))

				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, map[string]any{
					"vehicleId":      "car-0001",
					"model":          "model-x",
					"hwVersion":      "hw-2",
					"region":         "kr",
					"factory":        "ulsan-1",
					"currentVersion": "1.0.0",
				}, body)

				writeAPIResponse(t, w, tt.statusCode, tt.code, tt.message, otaclient.RegisterResponse{VehicleToken: "token-abc"})
			}))
			defer server.Close()

			client := otaclient.New(server.URL, server.Client())
			resp, err := client.Register(context.Background(), "enroll-key", otaclient.RegisterRequest{
				VehicleID:      "car-0001",
				Model:          "model-x",
				HWVersion:      "hw-2",
				Region:         "kr",
				Factory:        "ulsan-1",
				CurrentVersion: "1.0.0",
			})

			require.NoError(t, err)
			assert.Equal(t, "token-abc", resp.VehicleToken)
		})
	}
}

// VEHICLE-REQ-002
func TestClient_Register_InvalidSuccessData(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "빈 본문"},
		{name: "잘못된 JSON", body: `{"data":`},
		{name: "data 누락", body: `{"isSuccess":true,"code":"OK","vehicleToken":"token-abc"}`},
		{name: "data null", body: `{"isSuccess":true,"code":"OK","data":null}`},
		{name: "data 타입 불일치", body: `{"isSuccess":true,"code":"OK","data":[]}`},
		{name: "응답 크기 초과", body: `{"data":{"vehicleToken":"token-abc"}}` + strings.Repeat(" ", 64<<10)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := w.Write([]byte(tt.body))
				assert.NoError(t, err)
			}))
			defer server.Close()

			client := otaclient.New(server.URL, server.Client())
			_, err := client.Register(context.Background(), "enroll-key", otaclient.RegisterRequest{VehicleID: "car-0001"})

			require.Error(t, err)
		})
	}
}

// VEHICLE-REQ-002
func TestClient_Register_InvalidEnrollmentKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAPIResponse(t, w, http.StatusUnauthorized, otaclient.CodeInvalidEnrollmentKey, "등록 키가 올바르지 않습니다.", nil)
	}))
	defer server.Close()

	client := otaclient.New(server.URL, server.Client())
	_, err := client.Register(context.Background(), "wrong-key", otaclient.RegisterRequest{VehicleID: "car-0001"})

	require.Error(t, err)
	var apiErr *otaclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
	assert.Equal(t, otaclient.CodeInvalidEnrollmentKey, apiErr.Code)
	assert.Equal(t, "등록 키가 올바르지 않습니다.", apiErr.Message)
}

// VEHICLE-REQ-001
func TestClient_CheckIn_UpdateTarget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/vehicles/car-0001/check-in", r.URL.Path)
		assert.Equal(t, "Bearer vehicle-token", r.Header.Get("Authorization"))

		var body otaclient.CheckInRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "1.0.0", body.CurrentVersion)
		if assert.NotNil(t, body.LastUpdate) {
			assert.Equal(t, int64(1), body.LastUpdate.CampaignID)
		}

		writeAPIResponse(t, w, http.StatusOK, "OK", "요청에 성공했습니다.", map[string]any{
			"updateTarget": true, "campaignId": int64(9007199254740993), "nextCheckInSeconds": 30,
		})
	}))
	defer server.Close()

	client := otaclient.New(server.URL, server.Client())
	resp, err := client.CheckIn(context.Background(), "car-0001", "vehicle-token", otaclient.CheckInRequest{
		CurrentVersion: "1.0.0",
		LastUpdate: &otaclient.LastUpdate{
			CampaignID: 1,
			Result:     "SUCCEEDED",
			FinishedAt: time.Now(),
		},
	})

	require.NoError(t, err)
	assert.True(t, resp.UpdateTarget)
	assert.Equal(t, int64(9007199254740993), resp.CampaignID)
	assert.Equal(t, 30, resp.NextCheckInSeconds)
}

// VEHICLE-REQ-001
func TestClient_CheckIn_LastUpdateEdgeID(t *testing.T) {
	tests := []struct {
		name   string
		edgeID string
	}{
		{name: "실제로 받은 Edge를 전송", edgeID: "edge-daejeon"},
		{name: "Edge를 모르면 필드를 생략"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					LastUpdate map[string]json.RawMessage `json:"lastUpdate"`
				}
				if assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) && assert.NotNil(t, body.LastUpdate) {
					if tt.edgeID == "" {
						assert.NotContains(t, body.LastUpdate, "edgeId")
					} else {
						assert.Equal(t, `"`+tt.edgeID+`"`, string(body.LastUpdate["edgeId"]))
					}
				}

				writeAPIResponse(t, w, http.StatusOK, "OK", "요청에 성공했습니다.", otaclient.CheckInResponse{NextCheckInSeconds: 30})
			}))
			defer server.Close()

			client := otaclient.New(server.URL, server.Client())
			_, err := client.CheckIn(context.Background(), "car-0001", "vehicle-token", otaclient.CheckInRequest{
				CurrentVersion: "1.1.0",
				LastUpdate: &otaclient.LastUpdate{
					CampaignID: 1,
					Result:     "SUCCEEDED",
					EdgeID:     tt.edgeID,
					FinishedAt: time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC),
				},
			})

			require.NoError(t, err)
		})
	}
}

func TestClient_CheckIn_Location(t *testing.T) {
	tests := []struct {
		name     string
		location *otaclient.Location
		wantJSON string
	}{
		{name: "위치 있음", location: &otaclient.Location{Latitude: 37.5665, Longitude: 126.978}, wantJSON: `{"latitude":37.5665,"longitude":126.978}`},
		{name: "좌표가 모두 0", location: &otaclient.Location{}, wantJSON: `{"latitude":0,"longitude":0}`},
		{name: "위치 없음"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
					if tt.location == nil {
						assert.NotContains(t, body, "location")
					} else {
						assert.JSONEq(t, tt.wantJSON, string(body["location"]))
					}
				}
				writeAPIResponse(t, w, http.StatusOK, "OK", "요청에 성공했습니다.", otaclient.CheckInResponse{NextCheckInSeconds: 30})
			}))
			defer server.Close()

			client := otaclient.New(server.URL, server.Client())
			_, err := client.CheckIn(context.Background(), "car-0001", "vehicle-token", otaclient.CheckInRequest{
				CurrentVersion: "1.0.0",
				Location:       tt.location,
			})

			require.NoError(t, err)
		})
	}
}

func TestClient_CheckIn_UpdateProgress(t *testing.T) {
	tests := []struct {
		name       string
		status     string
		campaignID int64
		wantJSON   string
	}{
		{name: "대기 중이면 캠페인을 보내지 않음", status: "IDLE", wantJSON: `{"currentVersion":"1.0.0","lastUpdate":null,"status":"IDLE"}`},
		{name: "다운로드 중", status: "DOWNLOADING", campaignID: 7, wantJSON: `{"currentVersion":"1.0.0","lastUpdate":null,"status":"DOWNLOADING","campaignId":7}`},
		{name: "설치 중", status: "INSTALLING", campaignID: 7, wantJSON: `{"currentVersion":"1.0.0","lastUpdate":null,"status":"INSTALLING","campaignId":7}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if assert.NoError(t, err) {
					assert.JSONEq(t, tt.wantJSON, string(body))
				}
				writeAPIResponse(t, w, http.StatusOK, "OK", "요청에 성공했습니다.", otaclient.CheckInResponse{NextCheckInSeconds: 30})
			}))
			defer server.Close()

			client := otaclient.New(server.URL, server.Client())
			_, err := client.CheckIn(context.Background(), "car-0001", "vehicle-token", otaclient.CheckInRequest{
				CurrentVersion: "1.0.0",
				Status:         tt.status,
				CampaignID:     tt.campaignID,
			})

			require.NoError(t, err)
		})
	}
}

// VEHICLE-REQ-001
func TestClient_CheckIn_NoUpdateTarget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body otaclient.CheckInRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Nil(t, body.LastUpdate)

		writeAPIResponse(t, w, http.StatusOK, "OK", "요청에 성공했습니다.", otaclient.CheckInResponse{UpdateTarget: false, NextCheckInSeconds: 30})
	}))
	defer server.Close()

	client := otaclient.New(server.URL, server.Client())
	resp, err := client.CheckIn(context.Background(), "car-0001", "vehicle-token", otaclient.CheckInRequest{
		CurrentVersion: "1.0.0",
	})

	require.NoError(t, err)
	assert.False(t, resp.UpdateTarget)
	assert.Zero(t, resp.CampaignID)
	assert.Equal(t, 30, resp.NextCheckInSeconds)
}

// VEHICLE-REQ-001
func TestClient_CheckIn_Errors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		code       string
		message    string
	}{
		{name: "401 UNAUTHORIZED", statusCode: http.StatusUnauthorized, code: otaclient.CodeUnauthorized, message: "차량 토큰 인증에 실패했습니다."},
		{name: "403 VEHICLE_MISMATCH", statusCode: http.StatusForbidden, code: otaclient.CodeVehicleMismatch, message: "토큰의 차량과 요청 경로의 차량이 다릅니다."},
		{name: "500 INTERNAL_SERVER_ERROR", statusCode: http.StatusInternalServerError, code: "INTERNAL_SERVER_ERROR", message: "서버 내부 오류가 발생했습니다."},
		{name: "500 코드 없음", statusCode: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.code == "" {
					w.WriteHeader(tt.statusCode)
					return
				}
				writeAPIResponse(t, w, tt.statusCode, tt.code, tt.message, nil)
			}))
			defer server.Close()

			client := otaclient.New(server.URL, server.Client())
			_, err := client.CheckIn(context.Background(), "car-0001", "vehicle-token", otaclient.CheckInRequest{CurrentVersion: "1.0.0"})

			require.Error(t, err)
			var apiErr *otaclient.APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tt.statusCode, apiErr.StatusCode)
			assert.Equal(t, tt.code, apiErr.Code)
			assert.Equal(t, tt.message, apiErr.Message)
		})
	}
}

// VEHICLE-REQ-001
func TestClient_CheckIn_LimitsErrorMessage(t *testing.T) {
	html := "<html>" + strings.Repeat("오류 ", 12_000) + "</html>"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(html))
	}))
	defer server.Close()

	client := otaclient.New(server.URL, server.Client())
	_, err := client.CheckIn(context.Background(), "car-0001", "vehicle-token", otaclient.CheckInRequest{CurrentVersion: "1.0.0"})

	var apiErr *otaclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.Empty(t, apiErr.Code)
	require.LessOrEqual(t, len(apiErr.Message), 512)
	assert.True(t, strings.HasPrefix(apiErr.Message, "<html>"))
	assert.True(t, strings.HasSuffix(apiErr.Message, "..."))
	assert.True(t, utf8.ValidString(apiErr.Message))
}

// MANIFEST-REQ-001
func TestClient_GetManifest_Success(t *testing.T) {
	expiresAt := time.Now().Add(10 * time.Minute).Truncate(time.Second).UTC()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/vehicles/car-0001/campaigns/1/manifest", r.URL.Path)
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "Bearer vehicle-token", r.Header.Get("Authorization"))

		writeAPIResponse(t, w, http.StatusOK, "OK", "요청에 성공했습니다.", map[string]any{
			"campaignId":    int64(1),
			"targetVersion": "1.1.0",
			"fileSize":      1024,
			"sha256":        "abc123",
			"downloadUrl":   "https://cdn.example.com/firmware.bin?md5=x&expires=1",
			"urlExpiresAt":  expiresAt,
		})
	}))
	defer server.Close()

	client := otaclient.New(server.URL, server.Client())
	manifest, err := client.GetManifest(context.Background(), "car-0001", 1, "vehicle-token")

	require.NoError(t, err)
	assert.Equal(t, int64(1), manifest.CampaignID)
	assert.Equal(t, "1.1.0", manifest.TargetVersion)
	assert.Equal(t, int64(1024), manifest.FileSize)
	assert.Equal(t, "abc123", manifest.SHA256)
	assert.True(t, expiresAt.Equal(manifest.URLExpiresAt))
	assert.Nil(t, manifest.Edge)
	assert.Nil(t, manifest.FallbackURLs)
	assert.Empty(t, manifest.Signature)
	assert.Empty(t, manifest.KeyID)
}

// MANIFEST-REQ-001
func TestClient_GetManifest_Phase2Fields(t *testing.T) {
	distance := 3.2
	zero := 0.0
	tests := []struct {
		name         string
		distanceJSON json.RawMessage
		wantDistance *float64
	}{
		{name: "거리 있음", distanceJSON: json.RawMessage("3.2"), wantDistance: &distance},
		{name: "거리 0", distanceJSON: json.RawMessage("0"), wantDistance: &zero},
		{name: "거리 알 수 없음", distanceJSON: json.RawMessage("null")},
	}
	const expiresAt = "2026-10-28T11:00:00Z"
	signature := base64.StdEncoding.EncodeToString(make([]byte, 64))
	fallbackURLs := json.RawMessage(`[
		{"edgeId":"edge-daejeon","url":"https://daejeon.example.com/firmware.bin"},
		{"edgeId":"edge-busan","url":"https://busan.example.com/firmware.bin"}
	]`)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeAPIResponse(t, w, http.StatusOK, "OK", "요청에 성공했습니다.", map[string]any{
					"campaignId":    7,
					"targetVersion": "1.1.0",
					"fileSize":      1024,
					"sha256":        "abc123",
					"edge":          map[string]any{"edgeId": "edge-seoul", "distanceKm": tt.distanceJSON},
					"downloadUrl":   "https://seoul.example.com/firmware.bin",
					"fallbackUrls":  fallbackURLs,
					"urlExpiresAt":  expiresAt,
					"signature":     signature,
					"keyId":         "v1",
				})
			}))
			defer server.Close()

			client := otaclient.New(server.URL, server.Client())
			manifest, err := client.GetManifest(context.Background(), "car-0001", 7, "vehicle-token")

			require.NoError(t, err)
			assert.Equal(t, &otaclient.ManifestEdge{EdgeID: "edge-seoul", DistanceKM: tt.wantDistance}, manifest.Edge)
			assert.Equal(t, "https://seoul.example.com/firmware.bin", manifest.DownloadURL)
			assert.Equal(t, []otaclient.FallbackURL{
				{EdgeID: "edge-daejeon", URL: "https://daejeon.example.com/firmware.bin"},
				{EdgeID: "edge-busan", URL: "https://busan.example.com/firmware.bin"},
			}, manifest.FallbackURLs)
			assert.Equal(t, expiresAt, manifest.URLExpiresAt.Format(time.RFC3339))
			assert.Equal(t, signature, manifest.Signature)
			assert.Equal(t, "v1", manifest.KeyID)
		})
	}
}

// MANIFEST-REQ-001
func TestClient_GetManifest_RejectsMismatchedCampaignID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/vehicles/car-0001/campaigns/7/manifest", r.URL.Path)
		writeAPIResponse(t, w, http.StatusOK, "OK", "요청에 성공했습니다.", otaclient.Manifest{CampaignID: 8})
	}))
	defer server.Close()

	client := otaclient.New(server.URL, server.Client())
	manifest, err := client.GetManifest(context.Background(), "car-0001", 7, "vehicle-token")

	require.ErrorContains(t, err, "manifest campaign id 8 does not match requested id 7")
	assert.Equal(t, otaclient.Manifest{}, manifest)
}

// MANIFEST-REQ-001
func TestClient_GetManifest_EscapesVehicleID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/vehicles/car%2F1%3Fx=y/campaigns/9007199254740993/manifest", r.URL.EscapedPath())
		assert.Empty(t, r.URL.RawQuery)

		writeAPIResponse(t, w, http.StatusOK, "OK", "요청에 성공했습니다.", otaclient.Manifest{CampaignID: 9007199254740993})
	}))
	defer server.Close()

	client := otaclient.New(server.URL, server.Client())
	_, err := client.GetManifest(context.Background(), "car/1?x=y", 9007199254740993, "vehicle-token")

	require.NoError(t, err)
}

// MANIFEST-REQ-001
func TestClient_GetManifest_Errors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		code       string
		message    string
	}{
		{name: "404 CAMPAIGN_NOT_FOUND", statusCode: http.StatusNotFound, code: otaclient.CodeCampaignNotFound, message: "캠페인을 찾을 수 없습니다."},
		{name: "409 NOT_UPDATE_TARGET", statusCode: http.StatusConflict, code: otaclient.CodeNotUpdateTarget, message: "업데이트 대상 차량이 아닙니다."},
		{name: "410 CAMPAIGN_INACTIVE", statusCode: http.StatusGone, code: otaclient.CodeCampaignInactive, message: "캠페인이 활성 상태가 아닙니다."},
		{name: "409 CAMPAIGN_PAUSED", statusCode: http.StatusConflict, code: otaclient.CodeCampaignPaused, message: "캠페인이 일시 중지되었습니다."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeAPIResponse(t, w, tt.statusCode, tt.code, tt.message, nil)
			}))
			defer server.Close()

			client := otaclient.New(server.URL, server.Client())
			_, err := client.GetManifest(context.Background(), "car-0001", 1, "vehicle-token")

			require.Error(t, err)
			var apiErr *otaclient.APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tt.statusCode, apiErr.StatusCode)
			assert.Equal(t, tt.code, apiErr.Code)
			assert.Equal(t, tt.message, apiErr.Message)
		})
	}
}

// 서버가 같은 요청 ID로 로그를 남기도록 ctx에 담은 요청 ID를 헤더로 보낸다.
func TestClient_SendsRequestID(t *testing.T) {
	tests := []struct {
		name          string
		ctx           context.Context
		wantRequestID string
	}{
		{name: "요청 ID가 있으면 헤더로 보냄", ctx: otaclient.WithRequestID(context.Background(), "req-1"), wantRequestID: "req-1"},
		{name: "요청 ID가 없으면 헤더를 보내지 않음", ctx: context.Background()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tt.wantRequestID, r.Header.Get("X-Request-Id"))
				writeAPIResponse(t, w, http.StatusOK, "OK", "", otaclient.CheckInResponse{NextCheckInSeconds: 30})
			}))
			defer server.Close()

			client := otaclient.New(server.URL, server.Client())
			_, err := client.CheckIn(tt.ctx, "car-0001", "vehicle-token", otaclient.CheckInRequest{CurrentVersion: "1.0.0"})

			require.NoError(t, err)
		})
	}
}
