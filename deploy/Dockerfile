# bridge 镜像（12 §8.3）。多阶段构建：Go 在构建阶段编译，不依赖本机的 Go 版本（00 §1）。
# Claude Code 用固定版本：安装脚本把本机的这个版本拷到 deploy/vendor/claude（V0 E11 的做法），构建时核对版本号。
# 若本机尚未准备 deploy/vendor/claude，则跳过打包 claude（可先部署连通和自检，后续装好重构建即可）。
# 文转图用 Noto Sans CJK SC（06 §4.2，SIL Open Font License）：只拷贝无衬线的常规和粗体两个文件，不装整个字体包。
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

FROM debian:bookworm-slim AS fonts
RUN apt-get update \
 && apt-get install -y --no-install-recommends fonts-noto-cjk \
 && rm -rf /var/lib/apt/lists/*

FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tini tzdata \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -m -u 1000 agent
COPY --from=build /out/bridge /usr/local/bin/bridge
COPY --from=fonts /usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc /usr/share/fonts/opentype/noto/NotoSansCJK-Bold.ttc /usr/share/fonts/opentype/noto/
COPY --from=fonts /usr/share/doc/fonts-noto-cjk/copyright /usr/share/doc/fonts-noto-cjk/copyright
ARG CLAUDE_VERSION
ARG AGY_VERSION
COPY deploy/vendor /tmp/vendor
RUN if [ -x /tmp/vendor/claude ]; then \
      install -m 755 /tmp/vendor/claude /usr/local/bin/claude \
      && test "$(/usr/local/bin/claude --version | cut -d' ' -f1)" = "${CLAUDE_VERSION}" || (echo "Claude Code 版本不是 ${CLAUDE_VERSION}" && exit 1); \
    else \
      echo "未检测到 deploy/vendor/claude，跳过打包 Claude Code CLI"; \
    fi \
 && if [ -x /tmp/vendor/agy ]; then \
      install -m 755 /tmp/vendor/agy /usr/local/bin/agy \
      && ( [ -z "${AGY_VERSION}" ] || test "$(/usr/local/bin/agy --version | head -n1 | tr -d '\r')" = "${AGY_VERSION}" || (echo "Antigravity CLI 版本不是 ${AGY_VERSION}" && exit 1) ); \
    else \
      echo "未检测到 deploy/vendor/agy，跳过打包 Antigravity CLI"; \
    fi \
 && rm -rf /tmp/vendor
ENV TZ=Asia/Shanghai
USER agent
WORKDIR /srv
# tini 作为 1 号进程，回收子进程（12 §8.3）
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/bridge"]
CMD ["run", "-config", "/srv/config.toml", "-env", "/srv/.env"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s --retries=3 CMD ["/usr/local/bin/bridge", "health", "-config", "/srv/config.toml"]
