#!/usr/bin/env bash
# 按组件发布：bump 对应版本线 → commit → 打 tag → push。云端 CI 按组件按需构建/部署。
#   tools/release.sh server [patch|minor|major|X.Y.Z]   # 服务端/WebUI 根 VERSION + docs
#   tools/release.sh python [patch|minor|major|X.Y.Z]   # Python 受控端 agent/VERSION
#   tools/release.sh go     [patch|minor|major|X.Y.Z]   # Go 受控端 agent-go/VERSION
#   tools/release.sh [patch|minor|major]                # 兼容旧用法：按自上个 tag 以来改动自动判断组件
# 末尾加 --force 可跳过“该组件自上个 tag 无改动”的保护。
# 本地想跑测试：python -m pytest tests/unit tests/integration tests/contract tests/acceptance -m "not perf"
set -Eeuo pipefail
cd "$(git rev-parse --show-toplevel 2>/dev/null || echo .)"

# 检查全部未提交内容（staged、unstaged 与未跟踪文件），避免发布提交混入杂物。
[[ -z "$(git status --porcelain)" ]] || { echo "工作树有未提交改动（含已暂存/未跟踪），先 commit/stash" >&2; exit 1; }
[[ "$(git rev-parse --abbrev-ref HEAD)" == "main" ]] || { echo "只允许从 main 发布" >&2; exit 1; }
git fetch --quiet origin 2>/dev/null || true
[[ "$(git rev-list --count HEAD..origin/main)" == "0" ]] || { echo "本地落后 origin/main，先 pull --rebase" >&2; exit 1; }

FORCE=0
ARGS=()
for arg in "$@"; do
  case "$arg" in
    --force) FORCE=1 ;;
    *) ARGS+=("$arg") ;;
  esac
done
set -- "${ARGS[@]}"

COMPONENT=""
case "${1:-}" in
  server|python|go) COMPONENT="$1"; shift ;;
esac

last_tag="$(git describe --tags --abbrev=0 2>/dev/null || true)"
changed_since_last_tag() {
  [[ -n "$last_tag" ]] || return 0
  git diff --name-only "$last_tag"..HEAD -- "$1" | grep -q .
}

if [[ -z "$last_tag" && -z "$COMPONENT" ]]; then
  echo "尚无历史 tag 可推断组件，请显式指定 server|python|go" >&2
  exit 1
fi

if [[ -z "$COMPONENT" ]]; then
  if changed_since_last_tag agent; then
    if changed_since_last_tag agent-go; then
      echo "agent/ 与 agent-go/ 自 $last_tag 以来都有改动，请显式指定 server|python|go" >&2
      exit 1
    fi
    COMPONENT="python"
  elif changed_since_last_tag agent-go; then
    COMPONENT="go"
  elif changed_since_last_tag server || changed_since_last_tag webui; then
    COMPONENT="server"
  else
    echo "自 $last_tag 以来 server/webui/agent/agent-go 均无改动，无法推断发布组件；请显式指定 server|python|go" >&2
    exit 1
  fi
fi

if [[ "$FORCE" != "1" ]]; then
  case "$COMPONENT" in
    python)
      changed_since_last_tag agent || { echo "自 $last_tag 以来 agent/ 无改动：按约定不递增 Python 受控端版本号（确需发版加 --force）" >&2; exit 1; }
      ;;
    go)
      changed_since_last_tag agent-go || { echo "自 $last_tag 以来 agent-go/ 无改动：按约定不递增 Go 受控端版本号（确需发版加 --force）" >&2; exit 1; }
      ;;
  esac
fi

BUMP="${1:-patch}"
case "$COMPONENT" in
  server) VERSION_FILE="VERSION"; TAG_PREFIX="v" ;;
  python) VERSION_FILE="agent/VERSION"; TAG_PREFIX="python-agent-v" ;;
  go) VERSION_FILE="agent-go/VERSION"; TAG_PREFIX="go-agent-v" ;;
esac
case "$BUMP" in
  patch|minor|major)
    cur="$(tr -d '[:space:]' < "$VERSION_FILE")"
    IFS=. read -r ma mi pa <<<"$cur"
    case "$BUMP" in
      patch) v="$ma.$mi.$((pa + 1))" ;;
      minor) v="$ma.$((mi + 1)).0" ;;
      major) v="$((ma + 1)).0.0" ;;
    esac
    ;;
  [0-9]*.[0-9]*.[0-9]*) v="$BUMP" ;;
  *) echo "用法: tools/release.sh [server|python|go] [patch|minor|major|X.Y.Z]" >&2; exit 1 ;;
esac

python tools/set_version.py --component "$COMPONENT" "$v" >/dev/null
python tools/set_version.py --check >/dev/null
VER="$(tr -d '[:space:]' < "$VERSION_FILE")"
TAG="${TAG_PREFIX}${VER}"

# 发布令牌必须在修改版本/提交/打 tag 之前校验：缺令牌时不留半成品 release 状态。
TOKEN="${SHENMI_GITHUB_TOKEN:-}"
if [[ -z "$TOKEN" && -f .localdata/github-token ]]; then
  TOKEN="$(tr -d '[:space:]' < .localdata/github-token)"
fi
[[ -n "$TOKEN" ]] || { echo "缺发布令牌：设置 SHENMI_GITHUB_TOKEN 或写入 .localdata/github-token" >&2; exit 1; }

git add -u
git commit -q -m "chore(release): $TAG"
git tag -a "$TAG" -m "$TAG"

TOKEN="${SHENMI_GITHUB_TOKEN:-}"
if [[ -z "$TOKEN" && -f .localdata/github-token ]]; then
  TOKEN="$(tr -d '[:space:]' < .localdata/github-token)"
fi
[[ -n "$TOKEN" ]] || { echo "缺发布令牌：SHENMI_GITHUB_TOKEN 或 .localdata/github-token" >&2; exit 1; }

git push "https://H2O-ME:${TOKEN}@github.com/H2O-ME/observatory.git" main "$TAG"
echo "已推送 $TAG（$COMPONENT 版本线）→ 云端按需构建对应产物（进度看仓库 Actions 页）"
