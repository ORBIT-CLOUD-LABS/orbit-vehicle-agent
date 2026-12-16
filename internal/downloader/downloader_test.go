package downloader_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/downloader"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DOWNLOAD-REQ-001
func TestDownloader_Download_Success(t *testing.T) {
	content := []byte("firmware-image-bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(content)
	}))
	defer server.Close()

	dataDir := t.TempDir()
	d := downloader.New(dataDir, server.Client())

	result, err := d.Download(context.Background(), 1, server.URL, int64(len(content)), strings.ToUpper(sha256Hex(content)))
	require.NoError(t, err)

	assert.Equal(t, filepath.Join(dataDir, "downloads", "1.bin"), result.Path)
	assert.Equal(t, int64(len(content)), result.Size)
	assert.Equal(t, sha256Hex(content), result.SHA256)

	written, err := os.ReadFile(result.Path)
	require.NoError(t, err)
	assert.Equal(t, content, written)

	_, err = os.Stat(result.Path + ".tmp")
	assert.True(t, os.IsNotExist(err), "temp file should not remain after a successful download")
}

// DOWNLOAD-REQ-001
func TestDownloader_Download_SizeMismatch(t *testing.T) {
	content := []byte("firmware-image-bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(content)
	}))
	defer server.Close()

	dataDir := t.TempDir()
	d := downloader.New(dataDir, server.Client())

	_, err := d.Download(context.Background(), 1, server.URL, int64(len(content))+1, sha256Hex(content))
	require.Error(t, err)

	var downloadErr *downloader.Error
	require.ErrorAs(t, err, &downloadErr)
	assert.Equal(t, downloader.FailureDownloadFailed, downloadErr.Reason)

	assertNoFilesLeft(t, dataDir, 1)
}

// DOWNLOAD-REQ-001
func TestDownloader_Download_HashMismatch(t *testing.T) {
	content := []byte("firmware-image-bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(content)
	}))
	defer server.Close()

	dataDir := t.TempDir()
	d := downloader.New(dataDir, server.Client())

	_, err := d.Download(context.Background(), 1, server.URL, int64(len(content)), sha256Hex([]byte("different-content")))
	require.Error(t, err)

	var downloadErr *downloader.Error
	require.ErrorAs(t, err, &downloadErr)
	assert.Equal(t, downloader.FailureHashMismatch, downloadErr.Reason)

	assertNoFilesLeft(t, dataDir, 1)
}

// DOWNLOAD-REQ-001
func TestDownloader_Download_SignatureOrExpiredURL(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
	}{
		{name: "403 서명 틀림", statusCode: http.StatusForbidden},
		{name: "410 URL 만료", statusCode: http.StatusGone},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.statusCode)
			}))
			defer server.Close()

			dataDir := t.TempDir()
			d := downloader.New(dataDir, server.Client())

			_, err := d.Download(context.Background(), 1, server.URL, 10, "deadbeef")
			require.ErrorIs(t, err, downloader.ErrManifestExpired)
			assert.EqualError(t, err, fmt.Sprintf("cdn returned http %d: %s", tt.statusCode, downloader.ErrManifestExpired))

			var httpErr *downloader.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, tt.statusCode, httpErr.StatusCode)
		})
	}
}

// DOWNLOAD-REQ-001
func TestDownloader_Download_OriginFailure(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
	}{
		{name: "404 Origin에도 파일 없음", statusCode: http.StatusNotFound},
		{name: "502 CDN->Origin 오류", statusCode: http.StatusBadGateway},
		{name: "504 CDN->Origin 타임아웃", statusCode: http.StatusGatewayTimeout},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.statusCode)
			}))
			defer server.Close()

			dataDir := t.TempDir()
			d := downloader.New(dataDir, server.Client())

			_, err := d.Download(context.Background(), 1, server.URL, 10, "deadbeef")
			require.Error(t, err)

			var downloadErr *downloader.Error
			require.ErrorAs(t, err, &downloadErr)
			assert.Equal(t, downloader.FailureDownloadFailed, downloadErr.Reason)

			var httpErr *downloader.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, tt.statusCode, httpErr.StatusCode)
		})
	}
}

// DOWNLOAD-REQ-001
func TestDownloader_Download_ConnectionError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachableURL := server.URL
	server.Close()

	dataDir := t.TempDir()
	d := downloader.New(dataDir, http.DefaultClient)

	_, err := d.Download(context.Background(), 1, unreachableURL, 10, "deadbeef")
	require.Error(t, err)

	var downloadErr *downloader.Error
	require.ErrorAs(t, err, &downloadErr)
	assert.Equal(t, downloader.FailureDownloadFailed, downloadErr.Reason)

	var connErr *net.OpError
	require.ErrorAs(t, err, &connErr)
	assert.Equal(t, "dial", connErr.Op)

	var httpErr *downloader.HTTPError
	assert.False(t, errors.As(err, &httpErr))
}

func TestDownloader_Download_Timeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	client := server.Client()
	client.Timeout = 50 * time.Millisecond
	d := downloader.New(t.TempDir(), client)

	_, err := d.Download(context.Background(), 1, server.URL, 10, "deadbeef")

	var downloadErr *downloader.Error
	require.ErrorAs(t, err, &downloadErr)
	assert.Equal(t, downloader.FailureDownloadFailed, downloadErr.Reason)

	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	assert.True(t, netErr.Timeout())
}

func TestDownloader_Download_IdleTimeout_StalledBody(t *testing.T) {
	content := []byte("firmware-image-bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(content[:len(content)/2])
		w.(http.Flusher).Flush()
		// 연결을 닫지 않고 멈춘다. 상대가 RST·FIN 없이 사라진 경우를 흉내 낸다.
		<-r.Context().Done()
	}))
	defer server.Close()

	// 유휴 타임아웃이 동작하지 않으면 테스트가 이 시간 뒤에 끝난다.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dataDir := t.TempDir()
	d := downloader.New(dataDir, server.Client(), downloader.WithIdleTimeout(50*time.Millisecond))

	_, err := d.Download(ctx, 1, server.URL, int64(len(content)), sha256Hex(content))

	require.ErrorIs(t, err, downloader.ErrIdleTimeout)
	assert.NotErrorIs(t, err, context.Canceled, "idle timeout must not look like a shutdown")
	assert.NoError(t, ctx.Err(), "idle timeout must not cancel the caller's context")
	var downloadErr *downloader.Error
	require.ErrorAs(t, err, &downloadErr)
	assert.Equal(t, downloader.FailureDownloadFailed, downloadErr.Reason)
	partial, err := os.ReadFile(d.Path(1) + ".tmp")
	require.NoError(t, err)
	assert.Equal(t, content[:len(content)/2], partial)
}

func TestDownloader_Download_Resume(t *testing.T) {
	first := []byte("firmware-image")
	const offset = 5
	tests := []struct {
		name         string
		content      []byte
		wantRange    string
		contentRange string
		body         []byte
		wantMismatch bool
		wantBadRange bool
	}{
		{name: "다음 Edge에서 이어받기", content: first, wantRange: "bytes=5-", contentRange: "bytes 5-13/14", body: first[offset:]},
		{name: "Range를 무시한 전체 응답", content: first, wantRange: "bytes=5-", body: first},
		{name: "매니페스트 해시 변경", content: []byte("another image!"), body: []byte("another image!")},
		{name: "잘못된 시작 위치", content: first, wantRange: "bytes=5-", contentRange: "bytes 4-13/14", body: first[offset-1:], wantBadRange: true},
		{name: "이어받은 파일의 해시 불일치", content: first, wantRange: "bytes=5-", contentRange: "bytes 5-13/14", body: []byte("xxxxxxxxx"), wantMismatch: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Empty(t, r.Header.Get("Range"))
				w.Header().Set("Content-Length", fmt.Sprint(len(first)))
				_, _ = w.Write(first[:offset])
			}))
			defer stalled.Close()
			dataDir := t.TempDir()
			d := downloader.New(dataDir, stalled.Client())
			_, err := d.Download(context.Background(), 1, stalled.URL, int64(len(first)), sha256Hex(first))
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)

			if tt.wantRange != "" {
				unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, tt.wantRange, r.Header.Get("Range"))
					w.WriteHeader(http.StatusServiceUnavailable)
				}))
				defer unavailable.Close()
				_, err = d.Download(context.Background(), 1, unavailable.URL, int64(len(first)), sha256Hex(first))
				var httpErr *downloader.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusServiceUnavailable, httpErr.StatusCode)
			}

			fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tt.wantRange, r.Header.Get("Range"))
				if tt.contentRange != "" {
					w.Header().Set("Content-Range", tt.contentRange)
					w.WriteHeader(http.StatusPartialContent)
				}
				_, _ = w.Write(tt.body)
			}))
			defer fallback.Close()

			// 디스크에 저장된 부분으로 새 다운로더에서도 이어받는다.
			d = downloader.New(dataDir, fallback.Client())
			result, err := d.Download(context.Background(), 1, fallback.URL, int64(len(tt.content)), strings.ToUpper(sha256Hex(tt.content)))
			switch {
			case tt.wantBadRange:
				require.ErrorIs(t, err, downloader.ErrInvalidContentRange)
				partial, err := os.ReadFile(d.Path(1) + ".tmp")
				require.NoError(t, err)
				assert.Equal(t, first[:offset], partial)
			case tt.wantMismatch:
				var downloadErr *downloader.Error
				require.ErrorAs(t, err, &downloadErr)
				assert.Equal(t, downloader.FailureHashMismatch, downloadErr.Reason)
				assertNoFilesLeft(t, dataDir, 1)
			default:
				require.NoError(t, err)
				assert.Equal(t, sha256Hex(tt.content), result.SHA256)
				if tt.contentRange == "" {
					assert.Zero(t, result.ResumedFrom)
				} else {
					assert.Equal(t, int64(offset), result.ResumedFrom)
				}
				written, err := os.ReadFile(result.Path)
				require.NoError(t, err)
				assert.Equal(t, tt.content, written)
				entries, err := os.ReadDir(filepath.Dir(result.Path))
				require.NoError(t, err)
				require.Len(t, entries, 1)
			}
		})
	}
}

func TestDownloader_Download_RangeNotSatisfiable(t *testing.T) {
	content := []byte("firmware-image")
	sha := sha256Hex(content)
	tests := []struct {
		name             string
		hasPartial       bool
		finalStatus      int
		wantRequestCount int32
	}{
		{name: "부분 파일 삭제 후 전체 다운로드", hasPartial: true, finalStatus: http.StatusOK, wantRequestCount: 2},
		{name: "전체 요청도 416이면 종료", hasPartial: true, finalStatus: http.StatusRequestedRangeNotSatisfiable, wantRequestCount: 2},
		{name: "전체 요청의 5xx를 반환", hasPartial: true, finalStatus: http.StatusBadGateway, wantRequestCount: 2},
		{name: "처음부터 전체 요청이면 재시도하지 않음", finalStatus: http.StatusRequestedRangeNotSatisfiable, wantRequestCount: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			tmpPath := filepath.Join(dataDir, "downloads", "1.bin.tmp")
			shaPath := tmpPath + ".sha256"
			if tt.hasPartial {
				require.NoError(t, os.MkdirAll(filepath.Dir(tmpPath), 0o750))
				require.NoError(t, os.WriteFile(tmpPath, []byte("stale"), 0o600))
				require.NoError(t, os.WriteFile(shaPath, []byte(sha), 0o600))
			}

			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 && tt.hasPartial {
					assert.Equal(t, "bytes=5-", r.Header.Get("Range"))
					w.Header().Set("Content-Range", "bytes */14")
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				assert.Empty(t, r.Header.Get("Range"))
				assert.NoFileExists(t, tmpPath)
				assert.NoFileExists(t, shaPath)
				w.WriteHeader(tt.finalStatus)
				if tt.finalStatus == http.StatusOK {
					_, _ = w.Write(content)
				}
			}))
			defer server.Close()

			d := downloader.New(dataDir, server.Client())
			result, err := d.Download(context.Background(), 1, server.URL, int64(len(content)), sha)
			assert.Equal(t, tt.wantRequestCount, requests.Load())
			if tt.finalStatus != http.StatusOK {
				var httpErr *downloader.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, tt.finalStatus, httpErr.StatusCode)
				assertNoFilesLeft(t, dataDir, 1)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, sha, result.SHA256)
			assert.Zero(t, result.ResumedFrom)
			written, err := os.ReadFile(result.Path)
			require.NoError(t, err)
			assert.Equal(t, content, written)
		})
	}
}

func TestDownloader_Download_IdleTimeout_SlowBodyKeepsGoing(t *testing.T) {
	const (
		idleTimeout = 100 * time.Millisecond
		chunkDelay  = 20 * time.Millisecond
	)
	// 1바이트씩 보내 전체 시간(8 × chunkDelay)이 idleTimeout을 넘게 한다.
	content := []byte("firmware")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, b := range content {
			time.Sleep(chunkDelay)
			_, _ = w.Write([]byte{b})
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()

	d := downloader.New(t.TempDir(), server.Client(), downloader.WithIdleTimeout(idleTimeout))

	start := time.Now()
	result, err := d.Download(context.Background(), 1, server.URL, int64(len(content)), sha256Hex(content))

	require.NoError(t, err)
	assert.Equal(t, int64(len(content)), result.Size)
	assert.Greater(t, time.Since(start), idleTimeout, "the whole download should outlast the idle timeout")
}

func TestDownloader_Download_IdleTimeout_CallerCancelIsNotIdleTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("firm"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	dataDir := t.TempDir()
	d := downloader.New(dataDir, server.Client(), downloader.WithIdleTimeout(time.Minute))

	_, err := d.Download(ctx, 1, server.URL, 10, "deadbeef")

	require.Error(t, err)
	assert.NotErrorIs(t, err, downloader.ErrIdleTimeout)
	partial, err := os.ReadFile(d.Path(1) + ".tmp")
	require.NoError(t, err)
	assert.Equal(t, "firm", string(partial))
}

// DOWNLOAD-REQ-001
func TestDownloader_Download_StopsReadingPastFileSize(t *testing.T) {
	const fileSize = 10
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, fileSize*2))
		w.(http.Flusher).Flush()
		// body를 닫지 않고 둔다. EOF까지 읽는 다운로더는 여기서 멈춘다.
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	dataDir := t.TempDir()
	d := downloader.New(dataDir, server.Client())

	_, err := d.Download(ctx, 1, server.URL, fileSize, "deadbeef")

	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded, "download should stop once it reads past fileSize")
	var downloadErr *downloader.Error
	require.ErrorAs(t, err, &downloadErr)
	assert.Equal(t, downloader.FailureDownloadFailed, downloadErr.Reason)
	assertNoFilesLeft(t, dataDir, 1)
}

// DOWNLOAD-REQ-001
func TestDownloader_Download_RejectsNonPositiveCampaignID(t *testing.T) {
	tests := []struct {
		name       string
		campaignID int64
	}{
		{name: "음수", campaignID: -1},
		{name: "0", campaignID: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := []byte("firmware-image-bytes")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(content)
			}))
			defer server.Close()

			root := t.TempDir()
			dataDir := filepath.Join(root, "data")
			d := downloader.New(dataDir, server.Client())

			_, err := d.Download(context.Background(), tt.campaignID, server.URL, int64(len(content)), sha256Hex(content))

			require.Error(t, err)
			assert.NoDirExists(t, filepath.Join(dataDir, "downloads"))
			assertNoFilesLeft(t, dataDir, tt.campaignID)
		})
	}
}

func TestDownloader_Clear(t *testing.T) {
	tests := []struct {
		name  string
		files []string
	}{
		{name: "받아 둔 펌웨어와 임시 파일", files: []string{"1.bin", "2.bin", "3.bin.tmp"}},
		{name: "디렉터리 없음", files: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := downloader.New(t.TempDir(), nil)
			downloadsDir := filepath.Dir(d.Path(1))
			if tt.files != nil {
				require.NoError(t, os.MkdirAll(downloadsDir, 0o750))
			}
			for _, name := range tt.files {
				require.NoError(t, os.WriteFile(filepath.Join(downloadsDir, name), []byte("firmware"), 0o600))
			}

			err := d.Clear(context.Background())

			require.NoError(t, err)
			assert.NoDirExists(t, downloadsDir)
		})
	}
}

func TestDownloader_Clear_CanceledContext(t *testing.T) {
	d := downloader.New(t.TempDir(), nil)
	path := d.Path(1)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte("firmware"), 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := d.Clear(ctx)

	require.ErrorIs(t, err, context.Canceled)
	assert.FileExists(t, path)
}

func assertNoFilesLeft(t *testing.T, dataDir string, campaignID int64) {
	t.Helper()

	downloadsDir := filepath.Join(dataDir, "downloads")
	entries, err := os.ReadDir(downloadsDir)
	if os.IsNotExist(err) {
		return
	}
	require.NoError(t, err)
	assert.Empty(t, entries, "no partial or stale files should remain after a failed %d download", campaignID)
}
