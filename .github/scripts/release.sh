#!/usr/bin/env bash
set -euo pipefail

TAG="${TAG:?TAG is required}"
REPO_URL="${REPO_URL:-https://github.com/goairix/gateway}"
MODULE_ROOT="github.com/goairix/gateway"

resolve_module() {
  if [[ "$TAG" == sdk/*/v* ]]; then
    local sub="${TAG%/v*}"
    MODULE_DIR="${sub}"
    MODULE_PATH="${MODULE_ROOT}/${sub}"
    VERSION="${TAG#${sub}/}"
    TAG_PREFIX="${sub}/v"
  elif [[ "$TAG" == sdk/v* ]]; then
    MODULE_DIR="sdk"
    MODULE_PATH="${MODULE_ROOT}/sdk"
    VERSION="${TAG#sdk/}"
    TAG_PREFIX="sdk/v"
  elif [[ "$TAG" == v* ]]; then
    MODULE_DIR="."
    MODULE_PATH="${MODULE_ROOT}"
    VERSION="${TAG}"
    TAG_PREFIX="v"
  else
    echo "Unsupported tag format: $TAG (expected v*, sdk/v*, or sdk/<backend>/v*)" >&2
    exit 1
  fi
}

cmd_resolve() {
  resolve_module
  local notes_file="${RUNNER_TEMP:-/tmp}/release-notes.md"
  local prev_tag
  # 按 SemVer 降序（prerelease 排在对应正式版之前）找到紧邻 TAG 之前的上一个版本；若 TAG 本身是最早版本则 prev_tag 为空。
  prev_tag="$(git -c versionsort.suffix=- tag --list "${TAG_PREFIX}*" --sort=-v:refname | awk -v cur="$TAG" 'found { print; exit } $0 == cur { found = 1 }' || true)"

  local pathspecs=()
  if [[ "$MODULE_DIR" == "sdk" ]]; then
    pathspecs=(sdk ':(exclude)sdk/etcd' ':(exclude)sdk/consul' ':(exclude)sdk/nacos' ':(exclude)sdk/k8s')
  else
    pathspecs=("${MODULE_DIR}")
  fi

  {
    echo "## ${MODULE_PATH} ${VERSION}"
    echo ""
    echo "### Install / Upgrade"
    echo '```bash'
    if [[ "$MODULE_DIR" == "." ]]; then
      echo "go install ${MODULE_PATH}/cmd/gateway@${VERSION}"
      echo "go install ${MODULE_PATH}/cmd/gateway-admin@${VERSION}"
    else
      echo "go get ${MODULE_PATH}@${VERSION}"
    fi
    echo '```'
    echo ""
    echo "### Changes"
    if [[ -n "$prev_tag" ]]; then
      git log --pretty=format:'- %s (%h)' "${prev_tag}..${TAG}" -- "${pathspecs[@]}"
      echo ""
      echo ""
      echo "**Full Changelog**: ${REPO_URL}/compare/${prev_tag}...${TAG}"
    else
      git log --pretty=format:'- %s (%h)' -n 30 "${TAG}" -- "${pathspecs[@]}"
      echo ""
    fi
  } > "$notes_file"

  if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
    {
      echo "module_dir=${MODULE_DIR}"
      echo "module_path=${MODULE_PATH}"
      echo "version=${VERSION}"
      echo "notes_file=${notes_file}"
    } >> "$GITHUB_OUTPUT"
  fi
}

cmd_publish() {
  resolve_module
  local notes_file="${NOTES_FILE:?NOTES_FILE is required}"
  local prerelease_flag=()
  if [[ "$VERSION" == *-* ]]; then
    prerelease_flag+=(--prerelease)
  fi
  if gh release view "$TAG" >/dev/null 2>&1; then
    gh release edit "$TAG" --title "${TAG}" --notes-file "$notes_file"
  else
    gh release create "$TAG" --title "${TAG}" --notes-file "$notes_file" "${prerelease_flag[@]}"
  fi
}

cmd_warm() {
  resolve_module
  local url="https://proxy.golang.org/${MODULE_PATH}/@v/${VERSION}.info"
  echo "Warming Go module proxy: ${url}"
  curl -fsSL "$url" >/dev/null || true
}

case "${1:-}" in
  resolve) cmd_resolve ;;
  publish) cmd_publish ;;
  warm)    cmd_warm ;;
  *)
    echo "Usage: $0 {resolve|publish|warm}" >&2
    exit 1
    ;;
esac
