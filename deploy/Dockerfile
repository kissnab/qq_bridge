# bridge 镜像（12 §8.3）。多阶段构建：Go 在构建阶段编译，不依赖本机的 Go 版本（00 §1）。
# Claude Code 用固定版本：安装脚本把本机的这个版本拷到 deploy/vendor/claude（V0 E11 的做法），构建时核对版本号。
# 文转图用的字体在 P1 后期加入；在那之前长内容用合并转发。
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
ARG CLAUDE_VERSION
COPY deploy/vendor/claude /usr/local/bin/claude
RUN test "$(/usr/local/bin/claude --version | cut -d' ' -f1)" = "${CLAUDE_VERSION}" || (echo "Claude Code 版本不是 ${CLAUDE_VERSION}" && exit 1)
ENV TZ=Asia/Shanghai
USER agent
WORKDIR /srv
# tini 作为 1 号进程，回收子进程（12 §8.3）
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/bridge"]
CMD ["run", "-config", "/srv/config.toml", "-env", "/srv/.env"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s --retries=3 CMD ["/usr/local/bin/bridge", "health", "-config", "/srv/config.toml"]
