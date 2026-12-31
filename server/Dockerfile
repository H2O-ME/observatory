# syntax=docker/dockerfile:1
# Observatory 控制服务器（0.3.0）
#
#
# 多阶段：控制台由同一 commit 在镜像里构建，容器不会 serve 过期的 WebUI。
# 版本来自仓库根 VERSION，并写入镜像 label（构建期通过 BUILD_VERSION 注入）。
#
# 0.3.0 容器卫生（A24）：
#   * 非 root 用户运行（OBS_UID，默认 10001）；
#   * 根文件系统只读（由 compose 的 read_only 保证），只有 /data 与 /tmp 可写；
#   * /certs 只读挂载，证书文件属主为容器 UID（setup.sh 负责 chown）。

FROM node:20-alpine AS webui

WORKDIR /build
# 0.3.8 起 webui 用 pnpm（webui/pnpm-lock.yaml）；corepack 按 package.json
# 的 packageManager 字段固定版本，保证依赖树可复现。
COPY webui/package.json webui/pnpm-lock.yaml ./
RUN corepack enable && corepack prepare pnpm@10.33.0 --activate
# lockfile 失配必须让构建失败（与 CI 的 F62 红线一致）——回退安装会在生产
# 镜像里拉入从未验证过的依赖树（供应链漂移），绝不允许静默发生。
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile
COPY webui/ ./
RUN pnpm run build

# cloudflared 二进制（DSS RTSP 本地桥接用，免运行时安装）
FROM cloudflare/cloudflared:latest AS cloudflared-bin

# 静态 ffmpeg 二进制（DSS 拉流转 MJPEG 用）
FROM mwader/static-ffmpeg:6.1.1 AS ffmpeg-bin


FROM python:3.12-slim

ARG BUILD_VERSION=dev
ARG OBS_UID=10001

LABEL org.opencontainers.image.title="Observatory" \
      org.opencontainers.image.description="Observatory 控制服务器" \
      org.opencontainers.image.version="${BUILD_VERSION}"

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1 \
    OBS_DATA_DIR=/data \
    HOME=/tmp

# tzdata so log timestamps match the host; the application itself stores epoch
# milliseconds and is timezone-agnostic.
RUN apt-get update \
    && apt-get install -y --no-install-recommends tzdata ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY --from=cloudflared-bin /usr/local/bin/cloudflared /usr/local/bin/cloudflared
COPY --from=ffmpeg-bin /ffmpeg /usr/local/bin/ffmpeg
RUN chmod 0755 /usr/local/bin/cloudflared /usr/local/bin/ffmpeg

# 非 root 运行用户；/data 的所有权会被复制到命名卷初始内容里。
RUN groupadd --gid "${OBS_UID}" observatory \
    && useradd --uid "${OBS_UID}" --gid observatory --create-home --shell /usr/sbin/nologin observatory \
    && mkdir -p /srv /data \
    && chown -R observatory:observatory /srv /data

WORKDIR /srv

COPY --chown=observatory:observatory server/requirements.txt ./
RUN --mount=type=cache,target=/root/.cache/pip pip install -r requirements.txt

COPY --chown=observatory:observatory VERSION ./VERSION
COPY --chown=observatory:observatory server/observatory ./observatory

# The console is copied into the data volume at start-up by main.py, but a
# self-contained copy is baked in as the default so a fresh volume still works.
COPY --chown=observatory:observatory --from=webui /build/dist ./webui-dist

VOLUME ["/data"]

EXPOSE 8443

# TLS terminates here rather than in a separate reverse proxy: one container means
# one thing to reason about on a shared host.
USER observatory

# A11：只信任本机 nginx / Docker 网桥的转发头。若改为 CDN 直连 8443，
# 需要把 OBS_FORWARDED_ALLOW_IPS 换成 CDN 回源网段，并同时显式打开
# OBS_TRUST_FORWARDED_FOR。
# 0.3.1（F45/F16）：转发信任网段可经 .env 覆盖（默认收窄场景写 172.18.0.1）；
# --timeout-graceful-shutdown 15 与 compose 的 stop_grace_period: 30s 配合，
# 让 20s 长轮询在途连接先收到正常断连而不是 SIGKILL。
# 0.3.16：ws ping 放宽到 30/60——默认 20/20 在弱上行（学校 NAT）+ 实时控制流下
# 会被帧数据的 TCP 排队堵住 pong，真机 1011 keepalive ping timeout 断链。
# --no-access-log：外层 nginx（observatory_tls 格式仅记 $uri 不含 query）已记录访问日志，
# 避免 uvicorn 默认 access log 把 URL query 重复写进容器 stderr。
CMD ["sh", "-c", "uvicorn observatory.main:app --host 0.0.0.0 --port 8443 --ssl-keyfile /certs/server.key --ssl-certfile /certs/server.crt --proxy-headers --forwarded-allow-ips \"${OBS_FORWARDED_ALLOW_IPS:-127.0.0.1,172.16.0.0/12}\" --ws-ping-interval 30 --ws-ping-timeout 60 --timeout-graceful-shutdown 15 --no-server-header --no-access-log"]