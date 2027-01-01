<div align="center">

# orbit-vehicle-agent

차량에서 실행되는 ORBIT의 OTA 클라이언트입니다.<br>
OTA Server에 주기적으로 체크인하고, 업데이트 대상이면 CDN Edge에서 펌웨어를 다운로드해 검증과 설치를 진행합니다.<br>
부하 시험에서는 이 이미지로 차량마다 컨테이너를 하나씩 실행해 수천 대의 차량을 재현합니다.

[구조](#구조) | [주요 기능](#주요-기능) | [로컬 실행](#로컬-실행) | [설정](#설정) | [테스트](#테스트) | [배포](#배포) | [문서](#문서)

</div>

## 구조

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.svg">
  <img src="docs/images/overview-light.svg" alt="차량 에이전트가 OTA Server에 등록과 체크인을 하고, 대상이면 매니페스트를 받아 CDN Edge에서 펌웨어를 다운로드한 뒤 검증, 설치, 결과 보고를 진행하는 흐름" width="880">
</picture>

상태는 `IDLE`, `DOWNLOADING`, `INSTALLING` 세 가지입니다. 상태가 바뀔 때마다 파일에 먼저 저장하므로, 중간에 종료되어도 재시작 시 저장된 상태에서 이어서 진행합니다.

```text
cmd/agent                 진입점
internal
├── machine               등록, 체크인, 업데이트 상태 관리와 재시도
├── otaclient             OTA Server API 호출
├── downloader            펌웨어 다운로드, 이어받기, 크기와 해시 검증
├── firmwaresignature     펌웨어 서명 검증, 공개 키 내장
├── installer             펌웨어 파일 교체
├── state                 상태 파일 저장
├── location              차량 위치 생성
└── config                환경 변수 검증
```

기술: Go 1.27, zap, testify, distroless 이미지

## 주요 기능

| 기능 | 동작 |
| --- | --- |
| 체크인 | 현재 버전, 위치, 진행 상태를 전송합니다. 다음 체크인 시각은 서버가 응답한 간격의 ±20% 범위에서 무작위로 정해, 차량들의 요청이 한 시점에 몰리지 않게 합니다. |
| 업데이트 중 체크인 | 다운로드와 설치 중에도 체크인을 계속해 진행 상태를 전송합니다. |
| 이어받기 | 다운로드 중단 시 받은 부분을 보관하고, 다음 시도에서 `Range` 요청으로 나머지만 다운로드합니다. |
| 예비 Edge 전환 | Edge 장애나 무응답 시 매니페스트에 있는 다음 Edge에서 이어서 다운로드합니다. |
| 펌웨어 검증 | 크기, SHA-256, Ed25519 서명을 확인하고 현재보다 높은 버전만 설치합니다. |
| 설치 | 임시 파일로 복사한 뒤 한 번에 교체합니다. 설치 중 종료되어도 이전 펌웨어가 유지됩니다. |
| 결과 보고 | 성공 여부, 실패 사유, 다운로드한 Edge를 다음 체크인에 포함합니다. 전송에 성공할 때까지 보관합니다. |
| 재시도 | 연속 실패 시 대기 시간을 두 배씩 늘리고, 서버의 `Retry-After`를 반영합니다. |

## 로컬 실행

Go 1.27과 실행 중인 OTA Server가 필요합니다. 서버 실행 방법은 [orbit-server](https://github.com/ORBIT-CLOUD-LABS/orbit-server)에 있습니다.

```bash
VEHICLE_ID=local-001 \
VEHICLE_MODEL=AVANTE \
HW_VERSION=1.0 \
REGION=SEOUL \
FACTORY=ULSAN \
ENROLLMENT_KEY=local-enrollment-key \
OTA_SERVER_URL=http://localhost:8080 \
CHECKIN_INTERVAL=10 \
DATA_DIR=/tmp/orbit-agent \
INITIAL_VERSION=1.0.0 \
go run ./cmd/agent
```

`vehicle registered` 로그가 출력되면 정상입니다. 정상 체크인은 로그를 남기지 않습니다.

에이전트는 `internal/firmwaresignature/public_keys.json`에 있는 공개 키로 서명된 펌웨어만 설치합니다.
로컬 키로 서명한 펌웨어를 시험하려면 이 파일의 `v1` 값을 로컬 공개 키로 바꿔 실행하고, 변경한 내용은 커밋하지 않습니다.

## 설정

모든 설정은 환경 변수로 주입합니다. 필수 값이 없거나 형식이 잘못되면 시작하지 않습니다.

| 환경 변수 | 내용 |
| --- | --- |
| `VEHICLE_ID` | 차량 ID. 영문, 숫자, 하이픈으로 64자까지 |
| `VEHICLE_MODEL`, `HW_VERSION`, `REGION`, `FACTORY` | 차종, 하드웨어 버전, 지역, 공장. 캠페인 대상 판정에 사용합니다. |
| `ENROLLMENT_KEY` | 차량 등록 키 |
| `OTA_SERVER_URL` | OTA Server 주소 |
| `CHECKIN_INTERVAL` | 기본 체크인 간격(초). 서버가 간격을 응답하면 그 값을 사용합니다. |
| `DATA_DIR` | 상태와 펌웨어를 저장하는 폴더. 이미지의 기본값은 `/data`입니다. |
| `INITIAL_VERSION` | 처음 실행 시 펌웨어 버전. 이후에는 저장된 버전을 사용합니다. |

다음 값은 선택 사항입니다.

| 환경 변수 | 기본값 | 내용 |
| --- | --- | --- |
| `LATITUDE`, `LONGITUDE` | 없음 | 차량 위치. 두 값을 함께 지정하며, `wander`에는 필수입니다. |
| `LOCATION_MODE` | `fixed` | 위치를 바꾸는 방식. `fixed`는 고정, `wander`는 지정한 위치 주변, `route`는 서울에서 대전을 거쳐 부산까지, `roam`은 전국 이동 |
| `INSTALL_DELAY_SECONDS` | `0` | 설치에 걸리는 시간. 설치 중 장애를 시험할 때 사용합니다. |
| `OTA_RETRY_BACKOFF_MAX_SECONDS` | `300` | 재시도 대기 시간의 상한 |

등록 재시도 간격과 로그 항목은 [docs/release.md](docs/release.md)에 있습니다.

## 테스트

```bash
gofmt -l .
go vet ./...
go test -race ./...
```

`gofmt`는 출력이 없어야 정상입니다. 외부 서비스 없이 실행되며, OTA Server와 CDN Edge는 테스트용 HTTP 서버로 대신합니다.

## 배포

1. `develop`을 `main`에 머지합니다.
2. `main` 커밋에 `v1.2.3` 형식의 태그를 push합니다.
3. GitHub Actions가 테스트를 실행하고, 이미지를 GHCR에 버전 태그와 커밋 태그로 push합니다.
4. [orbit-loadtest](https://github.com/ORBIT-CLOUD-LABS/orbit-loadtest)의 관리 앱에서 버전을 선택해 차량 컨테이너를 실행합니다.

## 문서

| 문서 | 내용 |
| --- | --- |
| [docs/release.md](docs/release.md) | 이미지 발행, 재시도 설정, 로그 항목 |
| [docs/code-convention.md](docs/code-convention.md) | Go 코드 작성 규칙 |
| [docs/git-conventions.md](docs/git-conventions.md) | 이슈, 브랜치, 커밋, PR 규칙 |

전체 시스템은 [ORBIT 소개](https://github.com/ORBIT-CLOUD-LABS)에서 확인할 수 있습니다.
