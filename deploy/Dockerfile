# bridge 镜像（12 §8.3）。多阶段构建：Go 在构建阶段编译，不依赖本机的 Go 版本（00 §1）。
# P1 时加入固定版本的 Claude Code 和文转图用的字体。
ARG GO_VERSION=1.27.3

FROM golang:${GO_VERSION}-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG BRIDGE_VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/kissnab/claude_bridge/internal/ops.Version=${BRIDGE_VERSION}" \
    -o /out/bridge ./cmd/bridge

FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tini tzdata \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -m -u 1000 agent
COPY --from=build /out/bridge /usr/local/bin/bridge
ENV TZ=Asia/Shanghai
USER agent
WORKDIR /srv
# tini 作为 1 号进程，回收子进程（12 §8.3）
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/bridge"]
CMD ["run", "-config", "/srv/config.toml", "-env", "/srv/.env"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s --retries=3 CMD ["/usr/local/bin/bridge", "health", "-config", "/srv/config.toml"]
