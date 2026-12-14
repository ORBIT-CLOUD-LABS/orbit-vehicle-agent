package installer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/installer"
)

func writeSource(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, content, 0o600))
	return path
}

// 설치 §⑦ (docs/flow.md, 전용 REQ-ID 없음)
func TestInstaller_Install_Success(t *testing.T) {
	workDir := t.TempDir()
	dataDir := t.TempDir()
	content := []byte("verified-firmware-bytes")
	sourcePath := writeSource(t, workDir, "verified.bin", content)

	i := installer.New(dataDir)

	result, err := i.Install(context.Background(), sourcePath)
	require.NoError(t, err)

	wantPath := filepath.Join(dataDir, "firmware", "current.bin")
	assert.Equal(t, wantPath, result.Path)

	installed, err := os.ReadFile(wantPath)
	require.NoError(t, err)
	assert.Equal(t, content, installed)

	_, err = os.Stat(wantPath + ".tmp")
	assert.True(t, os.IsNotExist(err), "temp file should not remain after a successful install")
}

// 설치 §⑦ (docs/flow.md, 전용 REQ-ID 없음) — 재시작 후 같은 입력으로 재실행해도 결과가 같아야 한다
func TestInstaller_Install_IdempotentAcrossRestarts(t *testing.T) {
	workDir := t.TempDir()
	dataDir := t.TempDir()
	content := []byte("verified-firmware-bytes")
	sourcePath := writeSource(t, workDir, "verified.bin", content)

	first := installer.New(dataDir)
	firstResult, err := first.Install(context.Background(), sourcePath)
	require.NoError(t, err)

	// 재시작을 흉내 내기 위해 새 Installer 인스턴스를 사용한다 (메모리 상태 없음).
	second := installer.New(dataDir)
	secondResult, err := second.Install(context.Background(), sourcePath)
	require.NoError(t, err)

	assert.Equal(t, firstResult, secondResult)

	installed, err := os.ReadFile(secondResult.Path)
	require.NoError(t, err)
	assert.Equal(t, content, installed)

	entries, err := os.ReadDir(filepath.Join(dataDir, "firmware"))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "재실행 후에도 설치 위치에는 current.bin 하나만 남아야 한다")
}

var (
	previousFirmware = []byte("firmware-v1")
	nextFirmware     = []byte("firmware-v2")
)

// installPrevious는 이전 펌웨어를 지연 없이 설치해 두고, 다음 펌웨어 원본 경로와
// dataDir, current.bin 경로를 반환한다.
func installPrevious(t *testing.T) (sourcePath, dataDir, currentPath string) {
	t.Helper()
	workDir := t.TempDir()
	dataDir = t.TempDir()
	result, err := installer.New(dataDir).Install(context.Background(), writeSource(t, workDir, "v1.bin", previousFirmware))
	require.NoError(t, err)
	return writeSource(t, workDir, "v2.bin", nextFirmware), dataDir, result.Path
}

// startInstall은 Install을 goroutine에서 실행하고, 임시 파일이 생겨 교체 전
// 대기에 들어갈 때까지 기다린다. 반환한 채널로 Install의 에러를 받는다.
func startInstall(ctx context.Context, t *testing.T, i *installer.Installer, sourcePath, currentPath string) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := i.Install(ctx, sourcePath)
		done <- err
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(currentPath + ".tmp")
		return err == nil
	}, 5*time.Second, 5*time.Millisecond, "설치가 임시 파일을 만들어야 한다")
	return done
}

// #79 — 설치 시간 동안 current.bin은 이전 버전 그대로 남고, 끝나면 교체된다
func TestInstaller_Install_DelayKeepsPreviousInstallUntilDone(t *testing.T) {
	sourcePath, dataDir, currentPath := installPrevious(t)

	const delay = 100 * time.Millisecond
	start := time.Now()
	done := startInstall(context.Background(), t, installer.New(dataDir, installer.WithDelay(delay)), sourcePath, currentPath)

	during, err := os.ReadFile(currentPath)
	require.NoError(t, err)
	assert.Equal(t, previousFirmware, during, "기다리는 동안 current.bin을 바꾸면 안 된다")

	require.NoError(t, <-done)
	assert.GreaterOrEqual(t, time.Since(start), delay)

	installed, err := os.ReadFile(currentPath)
	require.NoError(t, err)
	assert.Equal(t, nextFirmware, installed)
}

// #79 — 기다리는 중 취소하면 설치 실패가 아니라 취소 에러로 멈추고, 임시 파일을 남기지 않는다
func TestInstaller_Install_CancelDuringDelay(t *testing.T) {
	sourcePath, dataDir, currentPath := installPrevious(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startInstall(ctx, t, installer.New(dataDir, installer.WithDelay(time.Hour)), sourcePath, currentPath)

	cancel()
	err := <-done

	require.ErrorIs(t, err, context.Canceled)
	var installErr *installer.Error
	assert.False(t, errors.As(err, &installErr), "취소는 설치 실패(*installer.Error)가 아니다")

	_, err = os.Stat(currentPath + ".tmp")
	assert.True(t, os.IsNotExist(err), "취소하면 임시 파일을 지워야 한다")

	installed, err := os.ReadFile(currentPath)
	require.NoError(t, err)
	assert.Equal(t, previousFirmware, installed, "취소한 설치가 current.bin을 바꾸면 안 된다")
}

// 설치 §⑦ (docs/flow.md, 전용 REQ-ID 없음)
func TestInstaller_Install_SourceFileMissing(t *testing.T) {
	workDir := t.TempDir()
	dataDir := t.TempDir()
	missingPath := filepath.Join(workDir, "does-not-exist.bin")

	i := installer.New(dataDir)

	_, err := i.Install(context.Background(), missingPath)
	require.Error(t, err)

	var installErr *installer.Error
	require.ErrorAs(t, err, &installErr)

	_, statErr := os.Stat(filepath.Join(dataDir, "firmware", "current.bin"))
	assert.True(t, os.IsNotExist(statErr), "실패한 설치는 current.bin을 남기지 않아야 한다")
}

// 설치 §⑦ (docs/flow.md, 전용 REQ-ID 없음) — 설치에 실패해도 이전에 설치된 버전은 그대로 남아야 한다
func TestInstaller_Install_FailureLeavesPreviousInstallIntact(t *testing.T) {
	workDir := t.TempDir()
	dataDir := t.TempDir()
	firstContent := []byte("good-firmware-v1")
	goodSource := writeSource(t, workDir, "good.bin", firstContent)

	i := installer.New(dataDir)
	firstResult, err := i.Install(context.Background(), goodSource)
	require.NoError(t, err)

	missingPath := filepath.Join(workDir, "does-not-exist.bin")
	_, err = i.Install(context.Background(), missingPath)
	require.Error(t, err)

	installed, err := os.ReadFile(firstResult.Path)
	require.NoError(t, err)
	assert.Equal(t, firstContent, installed, "실패한 설치 시도가 기존 설치를 덮어쓰면 안 된다")
}
