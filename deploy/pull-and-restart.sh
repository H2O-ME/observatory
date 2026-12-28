#!/usr/bin/env bash
# GHCR 拉取式部署（0.3.7 末重构）：镜像由 GitHub Actions 构建推 ghcr.io，
# 服务器只负责 拉镜像 → 切容器 → 健康验证 → 失败切回旧镜像。
# 受控端 exe 有更新时，在镜像健康通过后再从 GitHub Release 拉取并登记。
set -Eeuo pipefail
IFS=$'\n\t'
export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin${PATH:+:$PATH}"

cd /opt/observatory
SHA="${1:?usage: pull-and-restart.sh <sha> [agent_changed]}"
AGENT_CHANGED="${2:-false}"
compose() { docker compose -f deploy/docker-compose.yml --env-file server/.env "$@"; }

# 更新冻结开关：/opt/observatory/.update-freeze 存在时跳过受控端包登记。用于
# "受控端新版本已知有问题"时止血——否则 CI 只要动了 agent/** 就会把 Release 上
# 的坏包重新推给全量设备（2026-11-04 实测：坏 0.3.8 被这样重新上架，在线设备
# 秒被 offer 打死）。解冻：删掉该文件后手动 force_agent 重建。
if [[ -f /opt/observatory/.update-freeze ]]; then
  echo "WARN: 存在 /opt/observatory/.update-freeze，跳过受控端包登记（AGENT_CHANGED=$AGENT_CHANGED）"
  AGENT_CHANGED="false"
fi

register_agent_package() {
  mkdir -p /opt/observatory/agent/dist
  local tok rel asset name url sums_url expected sums actual
  tok="$(cat /opt/observatory/.gh_read_token)"
  rel="$(curl -fsSL --max-time 30 -H "Authorization: Bearer $tok" \
    "https://api.github.com/repos/H2O-ME/observatory/releases/tags/latest-agent")"
  asset="$(python3 -c "
import json,sys
d=json.loads(sys.stdin.read())
a=[x for x in d.get('assets',[]) if x['name'].endswith('.zip')][0]
print(a['name'], a['url'])
" <<<"$rel")"
  name="${asset%% *}"
  url="${asset##* }"
  echo "pulling agent package: $name"
  # SHA256SUMS 校验：这个 zip 会被推给全量在线受控端自动执行，必须先验完整性
  #（CI build-agent 会把 SHA256SUMS 与 zip 一起挂到 latest-agent Release）。
  sums_url="$(python3 -c "
import json,sys
d=json.loads(sys.stdin.read())
a=[x for x in d.get('assets',[]) if x['name']=='SHA256SUMS']
print(a[0]['url'] if a else '')
" <<<"$rel")"
  expected=""
  if [[ -n "$sums_url" ]]; then
    # PowerShell Set-Content 生成 CRLF；先去掉 \r 再按文件名精确匹配，
    # 且用 awk 避免 grep 无匹配时在 set -e/pipefail 下直接静默退出。
    sums="$(curl -fsSL --max-time 30 -H "Authorization: Bearer $tok" -H "Accept: application/octet-stream" "$sums_url" | tr -d '\r')"
    expected="$(awk -v name="$name" '$2 == name { print $1; exit }' <<<"$sums")"
  fi
  if [[ -z "$expected" ]]; then
    echo "ERROR: SHA256SUMS 缺失或没有 $name 的条目；拒绝登记未校验的受控端包" >&2
    exit 1
  fi
  curl -fsSL --max-time 300 -H "Authorization: Bearer $tok" -H "Accept: application/octet-stream" \
    "$url" -o "agent/dist/$name"
  actual="$(sha256sum "agent/dist/$name" | awk '{print $1}')"
  if [[ "$actual" != "$expected" ]]; then
    echo "ERROR: agent 包 sha256 不匹配（expected=$expected actual=$actual）；拒绝登记" >&2
    rm -f "agent/dist/$name"
    exit 1
  fi
  echo "agent package sha256 OK: $actual"
  # 登记进控制台（经 /data/tmp 中转避免 root 属主覆盖失败）
  docker cp "agent/dist/$name" "observatory-api:/data/tmp/$name"
  docker exec observatory-api rm -f "/data/packages/$name" >/dev/null 2>&1 || true
  docker exec -w /srv observatory-api python -m observatory.cli package-add "/data/tmp/$name"
  docker exec observatory-api rm -f "/data/tmp/$name" >/dev/null 2>&1 || true
}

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

# 5) 新镜像健康通过后才登记受控端包（部署/回滚失败时不污染包库）
if [[ "$AGENT_CHANGED" == "true" ]]; then
  register_agent_package
fi

echo "deployed ${SHA} successfully (image $(docker inspect --format '{{.Config.Image}}' observatory-api))"
