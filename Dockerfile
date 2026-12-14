# syntax=docker/dockerfile:1

FROM golang:1.27 AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 go build -trimpath -o /out/agent ./cmd/agent
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
ENV DATA_DIR=/data
# 프로세스의 로컬 시간대를 한국 시간으로 둔다(로그 시간 ts가 이를 따른다).
# 이미지에 zoneinfo가 있어 Go가 TZ로 시간대를 정하고, 컨테이너를 띄울 때
# -e TZ=UTC 등으로 바꿀 수 있다.
ENV TZ=Asia/Seoul

COPY --from=build /out/agent /agent
# 볼륨을 선언하기 전에 nonroot 소유로 만들어 둔다. 이미지에 없는 경로를
# VOLUME으로 선언하면 root 소유로 생겨 nonroot가 상태 파일을 쓰지 못한다.
COPY --from=build --chown=nonroot:nonroot /out/data /data
VOLUME ["/data"]

USER nonroot:nonroot
ENTRYPOINT ["/agent"]
