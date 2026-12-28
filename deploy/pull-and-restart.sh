#!/usr/bin/env bash
# GHCR 拉取式部署（0.3.7 末重构）：镜像由 GitHub Actions 构建推 ghcr.io，
# 服务器只负责 拉镜像 → 切容器 → 健康验证 → 失败切回旧镜像。
# 受控端包登记已与服务器部署解耦，由 CI 的 register-agent / register-agent-go
# job 在 GitHub runner 上下载校验后经 SSH 调 package-add 完成。
set -Eeuo pipefail
IFS=$'\n\t'
export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin${PATH:+:$PATH}"

cd /opt/observatory
SHA="${1:?usage: pull-and-restart.sh <sha>}"
compose() { docker compose -f deploy/docker-compose.yml --env-file server/.env "$@"; }

# 1) 记录旧镜像（秒级回滚锚点）+ 换库前 DB 快照（在线 SQLite backup，秒级）
OLD_IMAGE="$(docker inspect --format '{{.Config.Image}}' observatory-api 2>/dev/null || true)"
# `docker exec -i` 是必需的：没有 -i 时 stdin 不接管道，heredoc 根本进不去，
# 快照会静默失败（0.3.7 P4 部署时实际踩到，被下面的 || 吞掉）。
if ! docker exec -i observatory-api python - <<'PY'
import pathlib, sqlite3
src = pathlib.Path('/data/observatory.db'); dst = pathlib.Path('/data/.pre-deploy.db')
if src.exists():
    dst.unlink(missing_ok=True)
    with sqlite3.connect(src) as a, sqlite3.connect(dst) as b:
        a.backup(b)
PY
then
  echo "WARN: 换库前快照失败；应用自身的 pre-migrate 备份仍在 /data/backups/ 下" >&2
fi
if ! docker exec observatory-api test -s /data/.pre-deploy.db; then
  echo "WARN: /data/.pre-deploy.db 不存在或为空（回滚时请改用 /data/backups/pre-migrate-*.db）" >&2
fi

# 2) 拉镜像 + 切换（默认香港→ghcr 拉取；OBS_SKIP_PULL=1 表示 CI 已通过 docker load 预置本地镜像，
#    用于香港机出境到 ghcr.io 路由被机房清洗/攻击阻断时的直传兜底，后续健康检查与回滚逻辑完全不变）
export OBS_IMAGE_TAG="ghcr.io/h2o-me/observatory:${SHA}"
if [[ "${OBS_SKIP_PULL:-}" == "1" ]]; then
  echo "OBS_SKIP_PULL=1: 使用本地已预置镜像 ${OBS_IMAGE_TAG}（跳过 compose pull）"
  docker image inspect "$OBS_IMAGE_TAG" >/dev/null
else
  compose pull --quiet
fi
compose up -d --no-build

# 3) 健康验证（容器内直连，绕过反代/HostSplit 网络位形；容忍一次性 DB 迁移，最长 6 分钟）
ok=""
for i in $(seq 1 72); do
  st="$(docker inspect --format '{{.State.Status}}' observatory-api 2>/dev/null || echo gone)"
  case "$st" in
    restarting|exited|dead|gone) break ;;
  esac
  if docker exec observatory-api python -c \
    "import ssl,urllib.request as u;ctx=ssl._create_unverified_context();u.urlopen('https://127.0.0.1:8443/api/v1/health',context=ctx,timeout=4).read()" \
    >/dev/null 2>&1; then
    ok=1
    break
  fi
  sleep 5
done

# 4) 失败 → 切回旧镜像（DB 快照留在 /data/.pre-deploy.db 供 restore）
if [[ -z "$ok" ]]; then
  echo "health check FAILED; rolling back to ${OLD_IMAGE:-<none>}" >&2
  if [[ -n "$OLD_IMAGE" ]]; then
    OBS_IMAGE_TAG="$OLD_IMAGE" compose up -d --no-build
  fi
  exit 1
fi

# 5) 新镜像健康通过，部署完成（受控端包登记由 CI 独立 job 负责）
echo "deployed ${SHA} successfully (image $(docker inspect --format '{{.Config.Image}}' observatory-api))"
