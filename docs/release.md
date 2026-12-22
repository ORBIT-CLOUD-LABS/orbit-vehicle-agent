# 이미지 릴리스

차량 에이전트 이미지는 GHCR `ghcr.io/orbit-cloud-labs/orbit-vehicle-agent`에 올린다.
부하 시험 관리 앱(`orbit-loadtest`)이 io에서 이 이미지를 받아 차량마다 컨테이너를 띄운다.

## 올리는 법

develop을 main에 머지한 뒤, main 커밋에 `v<major>.<minor>.<patch>` 태그를 push한다.

```bash
git switch main && git pull
git tag v1.0.0
git push origin v1.0.0
```

`Release Image` 워크플로(`.github/workflows/release-image.yml`)가 `go test ./...`를 돌리고, 통과하면 이미지를 빌드해 두 태그로 올린다.

| 태그 | 예 | 쓰임 |
| --- | --- | --- |
| `<버전>` | `1.0.0` | 관리 앱에서 고르는 버전 |
| `sha-<커밋>` | `sha-cda123d…` | 어느 커밋으로 빌드했는지 확인 |

- 처음 올린 뒤 GHCR 패키지 설정에서 공개(Public)로 바꾼다. 저장소가 공개라 io에서 로그인 없이 받기 위해서다.
- 같은 버전 태그를 다시 쓰지 않는다. 고치면 다음 버전으로 올린다.

## 설치 시간 (`INSTALL_DELAY_SECONDS`)

기본 설치는 받은 펌웨어를 `firmware/current.bin`으로 복사만 하므로 몇 밀리초 만에 끝납니다.
그래서 `INSTALLING` 상태가 너무 짧아 부하 시험 관리 앱의 '설치 중 장애'(설치 중 전원 차단, 파일 손상 후 재부팅)를 걸기 어렵습니다.
컨테이너 환경 변수 `INSTALL_DELAY_SECONDS`를 주면, 실제 기기가 펌웨어를 쓰는 시간처럼 설치에 그만큼 걸립니다.

| 값 | 동작 |
| --- | --- |
| 없음 또는 `0` | 바로 설치합니다 (기본). |
| 양의 정수 (예: `30`) | 그 초만큼 `INSTALLING` 상태로 있다가 설치를 마칩니다. |
| 음수, 정수가 아닌 값 | 설정 오류로 시작에 실패합니다. |

- 기다리는 시점은 임시 파일(`current.bin.tmp`)로 복사한 뒤, `current.bin`으로 교체하기 전입니다. 기다리는 동안 `current.bin`은 이전 펌웨어 그대로 남습니다.
- 기다리는 중 종료 신호(SIGTERM, `docker stop`)를 받으면 임시 파일을 지우고, 설치 실패(`INSTALL_FAILED`)로 기록하지 않은 채 `INSTALLING` 상태로 멈춥니다.
- 도중에 꺼진 뒤(`docker kill` 포함) 다시 켜면 `INSTALLING`에서 받은 파일의 크기·해시·서명을 다시 확인하고 설치를 이어 갑니다. 이때도 설정한 시간만큼 다시 기다립니다.

## 시작 등록 재시도

시작할 때 DNS·연결 오류, 시간 초과, HTTP `429`·`5xx`가 발생하면 컨테이너를 종료하지 않고 등록을 다시 시도합니다. 등록이 성공하면 체크인을 시작합니다. 잘못된 요청이나 등록 키 거부(`400`·`401`·`403`)는 시작 오류로 반환합니다. 종료 신호를 받으면 등록 요청이나 재시도 대기를 중단합니다.

| 환경 변수 | 기본값 | 동작 |
| --- | --- | --- |
| `REGISTRATION_RETRY_INITIAL_SECONDS` | `5` | 첫 재시도 대기의 기준 간격입니다. |
| `REGISTRATION_RETRY_MAX_SECONDS` | `60` | jitter를 적용한 실제 대기 시간의 상한입니다. |

두 설정 모두 양의 정수(초)입니다. 연속 실패 시 기준 간격에서 대기를 두 배씩 늘리며, 상한이 기준 간격보다 낮으면 상한을 적용합니다. WARN 로그의 `retry_attempt`는 첫 재시도를 1로 세며, `next_wait`(초)는 다음 실제 대기 시간입니다.

## OTA 재시도 대기 상한 (`OTA_RETRY_BACKOFF_MAX_SECONDS`)

체크인이나 매니페스트 요청이 연속으로 실패하면 기본 간격부터 시작해 실패할 때마다 대기를 두 배로 늘립니다. 매니페스트가 실패하면 재시도 시각이 지난 뒤의 체크인에서 매니페스트를 다시 요청합니다. 그동안 체크인은 정상 주기로 계속합니다.

펌웨어 다운로드 실패(`DOWNLOAD_FAILED`, `HASH_MISMATCH`)에도 같은 방식과 상한을 적용합니다. 실패 결과는 다음 체크인에서 바로 보고하고, 같은 캠페인의 다음 다운로드만 재시도 시각이 지난 뒤의 체크인에서 시작합니다. 다운로드에 성공하거나, 캠페인이 바뀌거나, 업데이트 대상에서 빠지거나, 에이전트를 다시 시작하면 실패 횟수를 0으로 되돌립니다. 한 번의 시도 안에서 다른 Edge로 넘어가거나 같은 Edge에 다시 요청하는 간격은 바뀌지 않습니다.

`DOWNLOAD_FAILED`로 끝나면 받던 파일을 남겨 다음 시도에서 `Range` 요청으로 이어받습니다(`download completed` 로그의 `resumedFrom`). 파일의 크기나 SHA-256이 맞지 않거나, 마지막으로 시도한 Edge의 `Content-Range` 응답이 요청한 범위와 다르거나, 캠페인이 바뀌거나, 업데이트 대상에서 빠지거나, 에이전트를 `IDLE`에서 다시 시작하면 남긴 파일을 지우고 처음부터 받습니다.

설정 상한은 기본 300초이며, 환경 변수에 양의 정수(초)를 주면 바꿀 수 있습니다. 기본 요청 간격이 더 길면 그 간격을 실효 상한으로 사용합니다. `Retry-After`는 실효 상한까지 최소 대기 시간으로 반영합니다. 같은 `Retry-After`를 받은 차량들이 한꺼번에 재시도하지 않도록 그 위로 최대 20%의 jitter를 더하므로, 이때는 최종 대기가 실효 상한을 최대 20% 넘을 수 있습니다. 예를 들어 실효 상한이 300초일 때 `Retry-After`가 300초 이상이면 300~360초를 기다립니다.

부하 시험에는 상한 설정값을 기록합니다. 재시도 로그의 `consecutive_failures`와 `next_wait`(초)에서 실패 횟수와 대기 시간을 확인할 수 있습니다.

## 로그

에이전트는 JSON 로그(zap)를 표준 출력에 쓴다. 부하 시험에서 흐름을 따라가는 Info 로그는 아래와 같다.
필드 이름은 orbit-server 로그(`LogKeys`)와 같은 camelCase 이고, 시작 실패 로그(`agent stopped`)를 뺀 모든 줄에 `vehicleId` 가 붙는다.
시간(`ts`)은 ISO8601 문자열(`2026-12-14T15:36:28.380+0900`)이고, 이미지 기본 시간대는 `Asia/Seoul` 이다. 컨테이너 환경 변수 `TZ` 로 바꿀 수 있다(예: `TZ=UTC`).

| 메시지 | 언제 | `step` | 주요 필드 |
| --- | --- | --- | --- |
| `agent starting` | 시작 | | `initialVersion` |
| `vehicle registered` | 등록·재등록 성공 | `register` | `currentVersion`, `requestId` |
| `manifest received` | 매니페스트 수신 (다운로드 중 다시 받을 때 포함) | `manifest` | `campaignId`, `targetVersion`, `fileSize`, `edgeId`, `fallbackEdgeCount`, `requestId` |
| `state changed` | 상태 전이 (`IDLE`·`DOWNLOADING`·`INSTALLING`) | 들어가는 단계 | `from`, `to`, `campaignId`, `targetVersion`, `edgeId` |
| `download completed` | 펌웨어 다운로드 완료 | `download` | `campaignId`, `edgeId`, `fileSize`, `resumedFrom`(시작 바이트 위치, 처음부터 받으면 0), `duration`(초) |
| `firmware signature verified` | 펌웨어 서명 검증 통과 | `verify` | `campaignId`, `targetVersion`, `keyId` |
| `update finished` | 업데이트 결과 저장 | 결과가 정해진 단계 | `campaignId`, `result`, `failureReason`, `edgeId` |
| `update result reported` | 체크인으로 결과 보고 뒤 지움 | `report` | `campaignId`, `requestId` |

`step` 은 로그가 나온 흐름 단계다 (orbit `docs/flow.md` §3). 값은 `register`·`check_in`·`manifest`·`download`·`verify`·`install`·`report` 이고,
다음 주기에 재시도하는 Warn 로그(`check-in failed`, `fetch manifest failed`, `download failed` 등)와 다음 Edge로 넘어가는 Warn 로그(`switching download edge`: `edgeId`, `nextEdgeId`)에도 붙는다. 시작·종료·상태 저장 실패처럼 단계에 속하지 않는 로그에는 없다.

- `state changed`: `DOWNLOADING` 은 `download`, `INSTALLING` 은 `install`. 결과를 저장하며 `IDLE` 로 돌아가면 결과가 정해진 단계, 결과 없이 돌아가면(대상 아님, 같은 버전) 없다.
- `update finished`: `DOWNLOAD_FAILED` 는 `download`, `HASH_MISMATCH`·`SIGNATURE_INVALID`·`DOWNGRADE_REJECTED` 는 `verify`, 성공과 `INSTALL_FAILED` 는 `install`.

```bash
docker logs <컨테이너> | jq -c 'select(.step == "download")'
```

OTA 서버 요청마다 새 요청 ID를 `X-Request-Id` 헤더로 보낸다. 서버는 이 값을 자기 로그의 `requestId` 로 남기므로,
차량 로그의 `requestId` 로 서버 로그에서 같은 요청을 찾을 수 있다. 실패한 요청은 에러 메시지에 `ota request <요청 ID>` 로 붙는다.
