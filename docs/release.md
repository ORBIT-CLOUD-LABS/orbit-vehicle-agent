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

## 로그

에이전트는 JSON 로그(zap)를 표준 출력에 쓴다. 부하 시험에서 흐름을 따라가는 Info 로그는 아래와 같다.
필드 이름은 orbit-server 로그(`LogKeys`)와 같은 camelCase 이고, 시작 실패 로그(`agent stopped`)를 뺀 모든 줄에 `vehicleId` 가 붙는다.

| 메시지 | 언제 | 주요 필드 |
| --- | --- | --- |
| `agent starting` | 시작 | `initialVersion` |
| `vehicle registered` | 등록·재등록 성공 | `currentVersion`, `requestId` |
| `state changed` | 상태 전이 (`IDLE`·`DOWNLOADING`·`INSTALLING`) | `from`, `to`, `campaignId`, `targetVersion`, `edgeId` |
| `update finished` | 업데이트 결과 저장 | `campaignId`, `result`, `failureReason`, `edgeId` |
| `update result reported` | 체크인으로 결과 보고 뒤 지움 | `campaignId`, `requestId` |

OTA 서버 요청마다 새 요청 ID를 `X-Request-Id` 헤더로 보낸다. 서버는 이 값을 자기 로그의 `requestId` 로 남기므로,
차량 로그의 `requestId` 로 서버 로그에서 같은 요청을 찾을 수 있다. 실패한 요청은 에러 메시지에 `ota request <요청 ID>` 로 붙는다.
