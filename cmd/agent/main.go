// Command agent는 차량 에이전트의 진입점이다. 설정을 읽고 상태 저장소, OTA
// 클라이언트, 다운로더, 설치기, 상태 머신을 조립한 뒤, 종료 신호를 받을 때까지
// 등록·체크인·업데이트 루프를 실행한다.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/config"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/downloader"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/firmwaresignature"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/installer"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/location"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/machine"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/otaclient"
	"github.com/ORBIT-CLOUD-LABS/orbit-vehicle-agent/internal/state"
)

func main() {
	logger, err := newLoggerConfig().Build()
	if err != nil {
		fmt.Fprintf(os.Stderr, "build logger: %v\n", err)
		os.Exit(1)
	}
	defer logger.Sync()

	if err := run(context.Background(), logger); err != nil {
		logger.Fatal("agent stopped", zap.Error(err))
	}
}

// newLoggerConfig는 운영 로거 설정이다. 컨테이너 로그에서 바로 읽을 수 있게
// 시간(ts)을 epoch 초 대신 ISO8601로 남긴다. 시간대는 TZ 환경 변수를 따른다.
func newLoggerConfig() zap.Config {
	cfg := zap.NewProductionConfig()
	cfg.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	return cfg
}

// run은 설정을 읽고 에이전트를 조립한 뒤, ctx가 취소될 때까지 상태 머신을
// 구동한다. ctx는 호출자나 SIGINT/SIGTERM으로 취소되며, 이 취소는 진행 중인
// 모든 HTTP 요청과 체크인 루프에 전달된다. 정상 종료(ctx 취소)면 nil을
// 반환하고, 그 밖의 에러는 에이전트가 시작하지 못했다는 뜻이다 (flow.md ③:
// 등록 키가 틀리면 시작 실패로 끝난다).
func run(ctx context.Context, logger *zap.Logger) error {
	verifier, err := firmwaresignature.New()
	if err != nil {
		return fmt.Errorf("load firmware public keys: %w", err)
	}
	return runWithVerifier(ctx, logger, verifier)
}

func runWithVerifier(ctx context.Context, logger *zap.Logger, verifier machine.SignatureVerifier) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 컨테이너 로그를 여러 차량 것과 섞어 보거나 서버 로그와 대조할 수 있게
	// 모든 줄에 서버 로그와 같은 키로 차량 ID를 붙인다.
	logger = logger.With(zap.String("vehicleId", cfg.VehicleID))
	m := assemble(cfg, logger, verifier)

	logger.Info("agent starting",
		zap.String("initialVersion", cfg.InitialVersion),
		zap.String("otaServerUrl", cfg.OTAServerURL),
	)

	if err := m.Run(ctx, cfg.InitialVersion); err != nil {
		if errors.Is(err, context.Canceled) {
			logger.Info("shutdown signal received, agent stopped")
			return nil
		}
		return err
	}
	return nil
}

// assemble은 에이전트의 구성요소를 연결한다. 저장된 차량 상태, OTA 서버
// 클라이언트, 펌웨어 다운로더와 설치기, 그리고 이들을 구동하는 상태 머신이다.
func assemble(cfg config.Config, logger *zap.Logger, verifier machine.SignatureVerifier) *machine.Machine {
	store := state.NewStore(cfg.DataDir, cfg.VehicleID)
	ota := otaclient.New(cfg.OTAServerURL, newOTAHTTPClient())
	dl := downloader.New(cfg.DataDir, newCDNHTTPClient(), downloader.WithIdleTimeout(cdnBodyIdleTimeout))
	inst := installer.New(cfg.DataDir, installer.WithDelay(cfg.InstallDelay))

	identity := machine.VehicleIdentity{
		VehicleID: cfg.VehicleID,
		Model:     cfg.VehicleModel,
		HWVersion: cfg.HWVersion,
		Region:    cfg.Region,
		Factory:   cfg.Factory,
	}

	opts := []machine.Option{
		machine.WithCheckInInterval(cfg.CheckInInterval),
		machine.WithRetryBackoffMax(cfg.RetryBackoffMax),
		machine.WithRegistrationRetry(cfg.RegistrationRetryInitial, cfg.RegistrationRetryMax),
	}
	var locator machine.Locator
	switch cfg.LocationMode {
	case config.LocationWander:
		locator = location.NewWander(*cfg.Location, cfg.WanderRadiusKM, cfg.VehicleID, time.Now())
	case config.LocationRoute:
		// flow.md에 정의된 서울, 대전, 부산 Edge의 대표 좌표를 경유한다.
		waypoints := []location.Coordinates{
			{Latitude: 37.56, Longitude: 126.97},
			{Latitude: 36.35, Longitude: 127.38},
			{Latitude: 35.18, Longitude: 129.07},
		}
		locator = location.NewRoute(waypoints, cfg.RouteSpeedKMH, cfg.VehicleID, time.Now())
	case config.LocationRoam:
		locator = location.NewRoam(cfg.RoamSpeedKMH, cfg.VehicleID, time.Now())
	default:
		if cfg.Location != nil {
			locator = location.NewFixed(*cfg.Location)
		}
	}
	if locator != nil {
		opts = append(opts, machine.WithLocator(locator))
	}
	return machine.New(ota, dl, inst, store, verifier, logger, identity, cfg.EnrollmentKey, opts...)
}

const (
	// otaRequestTimeout은 OTA 서버 API 요청 하나에 허용하는 전체 시간이다.
	otaRequestTimeout = 30 * time.Second
	// cdnResponseHeaderTimeout은 CDN이 응답 헤더를 보내기까지 기다리는 시간이다.
	cdnResponseHeaderTimeout = 30 * time.Second
	// cdnBodyIdleTimeout은 CDN 응답 본문이 1바이트도 오지 않을 때 기다리는
	// 시간이다. 넘기면 그 요청을 끊고 다음 Edge로 넘어간다.
	cdnBodyIdleTimeout = 30 * time.Second
)

// newOTAHTTPClient는 OTA 서버 API용 HTTP 클라이언트를 만든다. 서버가 응답하지
// 않아도 체크인 루프가 멈추지 않도록 요청마다 전체 시간 제한을 둔다.
func newOTAHTTPClient() *http.Client {
	return &http.Client{Timeout: otaRequestTimeout}
}

// newCDNHTTPClient는 펌웨어 다운로드용 HTTP 클라이언트를 만든다. 본문은 크기에
// 따라 오래 걸릴 수 있어 전체 시간 제한은 두지 않고, 연결·TLS(기본 Transport)와
// 응답 헤더 대기 시간만 제한한다. 본문이 멈추는 경우는 다운로더의 유휴
// 타임아웃(cdnBodyIdleTimeout)이 끊는다.
func newCDNHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = cdnResponseHeaderTimeout
	return &http.Client{Transport: transport}
}
