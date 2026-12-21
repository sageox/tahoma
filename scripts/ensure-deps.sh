#!/usr/bin/env bash
# Shared dependency checks and automatic setup for local Tahoma startup.
#
# Can be sourced by setup.sh, scripts/dev-machine.sh, and justfile recipes (updating PATH
# in the caller's shell), or executed directly:
#   ./scripts/ensure-deps.sh docker
#   ./scripts/ensure-deps.sh docker go node
#
# When run interactively in a terminal, prompts with install/start choices before modifying
# anything. In non-interactive mode (no TTY, TAHOMA_SETUP_NONINTERACTIVE=1, or
# TAHOMA_AUTO_INSTALL_DEPS=1), installs automatically unless TAHOMA_NO_AUTO_INSTALL=1.
#
# Tool versions below are pinned to mise.toml and go.mod; bump the versions and SHA-256
# checksums together (verified by scripts/ci/ensure-deps.test.mjs).

TAHOMA_NODE_VERSION="22.23.5"
TAHOMA_NODE_MIN_MAJOR=22
TAHOMA_GO_VERSION="1.26.12"

_deps_log() { printf '%s\n' "$*" >&2; }
_deps_warn() { printf 'warning: %s\n' "$*" >&2; }
_deps_err() { printf 'error: %s\n' "$*" >&2; }

_deps_repo_root() {
  if [ -n "${TAHOMA_REPO_ROOT:-}" ]; then
    printf '%s' "$TAHOMA_REPO_ROOT"
  elif [ -f "$PWD/compose.yaml" ] || [ -f "$PWD/mise.toml" ]; then
    printf '%s' "$PWD"
  elif [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
    (cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
  else
    printf '%s' "$PWD"
  fi
}

_deps_tools_dir() {
  if [ -n "${TAHOMA_TOOLS_DIR:-}" ]; then
    printf '%s' "$TAHOMA_TOOLS_DIR"
  else
    printf '%s/data/tools' "$(_deps_repo_root)"
  fi
}

_deps_managed_node_dir() {
  printf '%s/node-v%s' "$(_deps_tools_dir)" "$TAHOMA_NODE_VERSION"
}

_deps_managed_go_dir() {
  printf '%s/go-%s' "$(_deps_tools_dir)" "$TAHOMA_GO_VERSION"
}

_deps_prepend_path() {
  local dir="$1"
  [ -d "$dir" ] || return 0
  case "$PATH" in
    "$dir"|"$dir":*) ;;
    *) PATH="${dir}:${PATH}" ;;
  esac
  export PATH
  hash -r 2>/dev/null || true
}

_deps_detect_os() {
  case "${TAHOMA_DEPS_OS:-$(uname -s)}" in
    Darwin) printf 'darwin' ;;
    Linux) printf 'linux' ;;
    *) return 1 ;;
  esac
}

_deps_detect_arch() {
  case "${TAHOMA_DEPS_ARCH:-$(uname -m)}" in
    arm64|aarch64) printf 'arm64' ;;
    x86_64|amd64) printf 'amd64' ;;
    *) return 1 ;;
  esac
}

_deps_is_interactive() {
  [ "${TAHOMA_SETUP_NONINTERACTIVE:-0}" != "1" ] || return 1
  [ "${TAHOMA_AUTO_INSTALL_DEPS:-0}" != "1" ] || return 1
  if [ -t 0 ]; then
    return 0
  elif [ -t 1 ] && [ -r /dev/tty ]; then
    return 0
  fi
  return 1
}

_deps_read_line() {
  local out=""
  if [ -t 0 ]; then
    IFS= read -r out || return 1
  elif [ -t 1 ] && [ -r /dev/tty ]; then
    IFS= read -r out </dev/tty || return 1
  else
    return 1
  fi
  out="${out#"${out%%[![:space:]]*}"}"
  out="${out%"${out##*[![:space:]]}"}"
  printf '%s' "$out"
}

_deps_prompt_out() {
  if [ -t 0 ]; then
    printf '%s' "$1" >&2
  else
    printf '%s' "$1" >/dev/tty
  fi
}

# Prompt the user to choose from "key|label" options. Prints the selected key on stdout.
_deps_choose_option() {
  local header="$1" default_idx="$2"
  shift 2
  local keys=() labels=()
  local item idx=0 choice=""
  for item in "$@"; do
    idx=$((idx + 1))
    keys[$idx]="${item%%|*}"
    labels[$idx]="${item#*|}"
  done

  _deps_prompt_out $'\n'"${header}"$'\n'
  local i=1
  while [ "$i" -le "$idx" ]; do
    _deps_prompt_out "  ${i}) ${labels[$i]}"$'\n'
    i=$((i + 1))
  done

  while true; do
    _deps_prompt_out "Choose [${default_idx}]: "
    if ! choice="$(_deps_read_line)"; then
      printf 'cancel'
      return 0
    fi
    [ -n "$choice" ] || choice="$default_idx"
    case "$choice" in
      ''|*[!0-9]*)
        _deps_prompt_out "Please enter a number between 1 and ${idx}."$'\n'
        continue
        ;;
    esac
    if [ "$choice" -ge 1 ] && [ "$choice" -le "$idx" ]; then
      printf '%s' "${keys[$choice]}"
      return 0
    fi
    _deps_prompt_out "Please enter a number between 1 and ${idx}."$'\n'
  done
}

# Official Node.js v22.23.5 SHA-256 digests from https://nodejs.org/dist/v22.23.5/SHASUMS256.txt
_deps_node_sha256() {
  case "$1" in
    darwin-arm64) printf 'e7131995759b61a0170b646010d2ad35a5d37b4cb0d471f3e8317eac6f742f3d' ;;
    darwin-x64)   printf 'c53383238206b9ae4db23c5d8a63645e2e753bec8ab51a49cc81939aa64e9422' ;;
    linux-arm64)  printf '8bd3dc69eee8f3f226315a80d7d1d4faccf217a4c8fae500168ac2e38f3bdba3' ;;
    linux-x64)    printf 'c54118104acc524633b5abe106bbf44a53126ec8b4e5fa105cb92b5d7de8a1a1' ;;
    *) return 1 ;;
  esac
}

# Official Go 1.26.12 SHA-256 digests from https://go.dev/dl/
_deps_go_sha256() {
  case "$1" in
    darwin-arm64) printf '8b4ad658d0e26c675a8ea1577dd19720e0abaa71d1b74745fb780e271889674d' ;;
    darwin-amd64) printf '2fe7122cfcb50fd1e41e804402900c9ff142bd00aa9e4ffaa0de4f0340b0b5e6' ;;
    linux-amd64)  printf '625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f' ;;
    linux-arm64)  printf 'f9d17b1a3568a74cf5ff519f43de64dd6b90460fb0fc875324b3df8aba991428' ;;
    *) return 1 ;;
  esac
}

_deps_verify_sha256() {
  local file="$1" expected="$2" actual=""
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$file" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$file" | awk '{print $1}')"
  elif command -v openssl >/dev/null 2>&1; then
    actual="$(openssl dgst -sha256 "$file" | awk '{print $NF}')"
  else
    _deps_err "cannot verify checksum of $(basename "$file") (missing sha256sum, shasum, and openssl)"
    return 1
  fi
  if [ "$actual" != "$expected" ]; then
    _deps_err "checksum mismatch for $(basename "$file"): expected ${expected}, got ${actual}"
    return 1
  fi
}

_deps_semver_ge() {
  local a="$1" b="$2" a1 a2 a3 b1 b2 b3
  IFS=. read -r a1 a2 a3 <<< "${a%%-*}"
  IFS=. read -r b1 b2 b3 <<< "${b%%-*}"
  a1="${a1:-0}"; a2="${a2:-0}"; a3="${a3:-0}"
  b1="${b1:-0}"; b2="${b2:-0}"; b3="${b3:-0}"
  case "$a1$a2$a3$b1$b2$b3" in
    ''|*[!0-9]*) return 1 ;;
  esac
  if [ "$a1" -ne "$b1" ]; then [ "$a1" -gt "$b1" ]; return; fi
  if [ "$a2" -ne "$b2" ]; then [ "$a2" -gt "$b2" ]; return; fi
  [ "$a3" -ge "$b3" ]
}

_deps_node_major() {
  local bin="${1:-node}" ver major
  ver="$("$bin" -v 2>/dev/null || true)"
  major="${ver#v}"
  major="${major%%.*}"
  case "$major" in
    ''|*[!0-9]*) return 1 ;;
  esac
  printf '%s' "$major"
}

_deps_node_bin_ok() {
  local bin_dir="$1" major
  [ -x "$bin_dir/node" ] && [ -x "$bin_dir/npm" ] || return 1
  major="$(_deps_node_major "$bin_dir/node")" || return 1
  [ "$major" -ge "$TAHOMA_NODE_MIN_MAJOR" ]
}

_deps_node_ok() {
  local major
  command -v node >/dev/null 2>&1 || return 1
  command -v npm >/dev/null 2>&1 || return 1
  major="$(_deps_node_major node)" || return 1
  [ "$major" -ge "$TAHOMA_NODE_MIN_MAJOR" ]
}

_deps_go_version() {
  local bin="${1:-go}" out
  out="$(GOTOOLCHAIN=local "$bin" version 2>/dev/null || true)"
  printf '%s\n' "$out" | sed -nE 's/^go version (devel )?go([0-9]+\.[0-9]+(\.[0-9]+)?).*/\2/p' | head -n1
}

_deps_go_bin_ok() {
  local bin_dir="$1" ver
  [ -x "$bin_dir/go" ] || return 1
  ver="$(GOROOT= _deps_go_version "$bin_dir/go")"
  [ -n "$ver" ] && _deps_semver_ge "$ver" "$TAHOMA_GO_VERSION"
}

_deps_go_ok() {
  local ver
  command -v go >/dev/null 2>&1 || return 1
  ver="$(_deps_go_version go)"
  [ -n "$ver" ] && _deps_semver_ge "$ver" "$TAHOMA_GO_VERSION"
}

_deps_find_mise() {
  if command -v mise >/dev/null 2>&1; then
    command -v mise
    return 0
  fi
  if [ -n "${HOME:-}" ] && [ -x "${HOME}/.local/bin/mise" ]; then
    printf '%s' "${HOME}/.local/bin/mise"
    return 0
  fi
  return 1
}

_deps_has_mise_config() {
  _deps_find_mise >/dev/null 2>&1 && [ -f "$(_deps_repo_root)/mise.toml" ]
}

_deps_can_download_node() {
  local os arch
  command -v curl >/dev/null 2>&1 || return 1
  command -v tar >/dev/null 2>&1 || return 1
  os="$(_deps_detect_os)" || return 1
  arch="$(_deps_detect_arch)" || return 1
  [ "$arch" = "amd64" ] && arch="x64"
  _deps_node_sha256 "${os}-${arch}" >/dev/null
}

_deps_can_download_go() {
  local os arch
  command -v curl >/dev/null 2>&1 || return 1
  command -v tar >/dev/null 2>&1 || return 1
  os="$(_deps_detect_os)" || return 1
  arch="$(_deps_detect_arch)" || return 1
  _deps_go_sha256 "${os}-${arch}" >/dev/null
}

_deps_activate_mise_tool() {
  local tool="$1" install="${2:-0}" mise_bin root bin_path bin_dir
  mise_bin="$(_deps_find_mise)" || return 1
  root="$(_deps_repo_root)"
  [ -f "$root/mise.toml" ] || return 1

  bin_path="$(cd "$root" && "$mise_bin" which "$tool" </dev/null 2>/dev/null || true)"
  if [ -z "$bin_path" ] && [ "$install" = "1" ]; then
    _deps_log "Installing ${tool} with mise (from mise.toml)..."
    if ! (cd "$root" && "$mise_bin" install "$tool" </dev/null >&2); then
      return 1
    fi
    bin_path="$(cd "$root" && "$mise_bin" which "$tool" </dev/null 2>/dev/null || true)"
  fi

  [ -n "$bin_path" ] && [ -x "$bin_path" ] || return 1
  bin_dir="$(dirname "$bin_path")"
  case "$tool" in
    node)
      _deps_node_bin_ok "$bin_dir" || return 1
      _deps_prepend_path "$bin_dir"
      ;;
    go)
      _deps_go_bin_ok "$bin_dir" || return 1
      unset GOROOT
      _deps_prepend_path "$bin_dir"
      ;;
    *)
      _deps_prepend_path "$bin_dir"
      ;;
  esac
  return 0
}

_deps_activate_docker_paths() {
  [ "$(_deps_detect_os || true)" = "darwin" ] || return 0
  command -v docker >/dev/null 2>&1 && return 0
  local app_dir="${TAHOMA_DOCKER_APP_DIR:-/Applications}" prefix
  if [ -x "$app_dir/Docker.app/Contents/Resources/bin/docker" ]; then
    _deps_prepend_path "$app_dir/Docker.app/Contents/Resources/bin"
  elif [ -n "${HOME:-}" ] && [ -x "${HOME}/.orbstack/bin/docker" ]; then
    _deps_prepend_path "${HOME}/.orbstack/bin"
  elif command -v brew >/dev/null 2>&1; then
    prefix="$(brew --prefix 2>/dev/null || true)"
    if [ -n "$prefix" ] && [ -x "$prefix/bin/docker" ]; then
      _deps_prepend_path "$prefix/bin"
    fi
  fi
}

# Activate already-installed managed tools in data/tools/, Docker app dirs, or mise (no network downloads).
activate_managed_tools() {
  local node_bin go_bin
  _deps_activate_docker_paths
  node_bin="$(_deps_managed_node_dir)/bin"
  go_bin="$(_deps_managed_go_dir)/bin"
  if ! _deps_node_ok; then
    if _deps_node_bin_ok "$node_bin"; then
      _deps_prepend_path "$node_bin"
    else
      _deps_activate_mise_tool node 0 || true
    fi
  fi
  if ! _deps_go_ok; then
    if _deps_go_bin_ok "$go_bin"; then
      unset GOROOT
      _deps_prepend_path "$go_bin"
    else
      _deps_activate_mise_tool go 0 || true
    fi
  fi
}

ensure_curl() {
  if command -v curl >/dev/null 2>&1; then
    return 0
  fi
  _deps_err "missing required command: curl"
  case "${TAHOMA_DEPS_OS:-$(uname -s)}" in
    Darwin) _deps_err "Install Xcode Command Line Tools (xcode-select --install) or Homebrew curl, then retry." ;;
    Linux)  _deps_err "Install curl with your package manager (for example: apt-get install -y curl), then retry." ;;
  esac
  return 1
}

_deps_docker_install_guide() {
  case "${TAHOMA_DEPS_OS:-$(uname -s)}" in
    Darwin)
      _deps_err "Install Docker Desktop (https://docs.docker.com/desktop/setup/install/mac-install/), OrbStack (brew install --cask orbstack), or Colima (brew install colima docker docker-compose docker-buildx), then retry."
      ;;
    Linux)
      _deps_err "Install Docker Engine with the Compose plugin (https://docs.docker.com/engine/install/), then retry."
      ;;
    *)
      _deps_err "Install Docker with the Compose plugin (https://docs.docker.com/get-docker/), then retry."
      ;;
  esac
}

_deps_link_brew_docker_plugins() {
  local prefix plugin src dst_dir
  prefix="$(brew --prefix 2>/dev/null || true)"
  [ -n "$prefix" ] || return 0
  dst_dir="${HOME}/.docker/cli-plugins"
  mkdir -p "$dst_dir"
  for plugin in docker-compose docker-buildx; do
    if [ ! -e "$dst_dir/$plugin" ]; then
      for src in \
        "$prefix/lib/docker/cli-plugins/$plugin" \
        "$prefix/opt/$plugin/bin/$plugin"; do
        if [ -x "$src" ]; then
          ln -sf "$src" "$dst_dir/$plugin"
          break
        fi
      done
    fi
  done
}

_deps_launch_macos_docker_runtime() {
  local runtime="$1"
  local app_dir="${TAHOMA_DOCKER_APP_DIR:-/Applications}"
  local timeout="${TAHOMA_DOCKER_START_TIMEOUT:-60}"
  local label=""

  case "$runtime" in
    orbstack)
      label="OrbStack"
      if [ -d "$app_dir/OrbStack.app" ] && command -v open >/dev/null 2>&1; then
        _deps_log "Starting ${label}..."
        open -g -a "$app_dir/OrbStack.app" >/dev/null 2>&1 || return 1
      elif command -v orb >/dev/null 2>&1; then
        _deps_log "Starting ${label}..."
        orb start >/dev/null 2>&1 || return 1
      else
        return 1
      fi
      ;;
    docker-desktop)
      label="Docker Desktop"
      if [ -d "$app_dir/Docker.app" ] && command -v open >/dev/null 2>&1; then
        _deps_log "Starting ${label}..."
        open -g -a "$app_dir/Docker.app" >/dev/null 2>&1 || return 1
      else
        return 1
      fi
      ;;
    rancher-desktop)
      label="Rancher Desktop"
      if [ -d "$app_dir/Rancher Desktop.app" ] && command -v open >/dev/null 2>&1; then
        _deps_log "Starting ${label}..."
        open -g -a "$app_dir/Rancher Desktop.app" >/dev/null 2>&1 || return 1
      else
        return 1
      fi
      ;;
    colima)
      label="Colima"
      if command -v colima >/dev/null 2>&1; then
        _deps_log "Starting ${label}..."
        colima start >&2 || return 1
      else
        return 1
      fi
      ;;
    *)
      return 1
      ;;
  esac

  if docker info >/dev/null 2>&1; then
    _deps_log "Docker daemon is ready."
    return 0
  fi

  _deps_log "Waiting for Docker daemon (up to ${timeout}s)..."
  local i=0
  while [ "$i" -lt "$timeout" ]; do
    sleep 1
    if docker info >/dev/null 2>&1; then
      _deps_log "Docker daemon is ready."
      return 0
    fi
    i=$((i + 1))
  done
  _deps_err "${label} did not start Docker within ${timeout}s; start Docker manually and retry"
  return 2
}

_deps_start_docker_macos() {
  [ "${TAHOMA_NO_AUTO_START_DOCKER:-0}" != "1" ] || return 1
  [ "${TAHOMA_NO_AUTO_INSTALL:-0}" != "1" ] || return 1
  [ "$(_deps_detect_os || true)" = "darwin" ] || return 1

  local app_dir="${TAHOMA_DOCKER_APP_DIR:-/Applications}"
  local ctx
  ctx="$(docker context show 2>/dev/null || true)"

  local preferred=""
  case "$ctx" in
    orbstack*) preferred="orbstack" ;;
    colima*) preferred="colima" ;;
    rancher-desktop*) preferred="rancher-desktop" ;;
    desktop-linux*) preferred="docker-desktop" ;;
  esac

  local available=()
  local order=("docker-desktop" "orbstack" "rancher-desktop" "colima")
  if [ -n "$preferred" ]; then
    order=("$preferred" "docker-desktop" "orbstack" "rancher-desktop" "colima")
  fi

  local rt seen=" "
  for rt in "${order[@]}"; do
    case "$seen" in *" ${rt} "*) continue ;; esac
    seen="${seen}${rt} "
    case "$rt" in
      orbstack)
        if { [ -d "$app_dir/OrbStack.app" ] && command -v open >/dev/null 2>&1; } || command -v orb >/dev/null 2>&1; then
          available+=("orbstack|Start OrbStack")
        fi
        ;;
      docker-desktop)
        if [ -d "$app_dir/Docker.app" ] && command -v open >/dev/null 2>&1; then
          available+=("docker-desktop|Start Docker Desktop")
        fi
        ;;
      rancher-desktop)
        if [ -d "$app_dir/Rancher Desktop.app" ] && command -v open >/dev/null 2>&1; then
          available+=("rancher-desktop|Start Rancher Desktop")
        fi
        ;;
      colima)
        if command -v colima >/dev/null 2>&1; then
          available+=("colima|Start Colima")
        fi
        ;;
    esac
  done

  [ "${#available[@]}" -gt 0 ] || return 1

  local chosen="${available[0]%%|*}"
  if _deps_is_interactive; then
    local opts=("${available[@]}" "cancel|Cancel (start Docker manually)")
    chosen="$(_deps_choose_option "Docker daemon is not running. How would you like to start Docker?" 1 "${opts[@]}")"
    if [ "$chosen" = "cancel" ]; then
      return 1
    fi
  fi

  _deps_launch_macos_docker_runtime "$chosen"
}

_deps_install_docker_macos_interactive() {
  [ "${TAHOMA_NO_AUTO_INSTALL:-0}" != "1" ] || return 1
  [ "$(_deps_detect_os || true)" = "darwin" ] || return 1
  _deps_is_interactive || return 1
  command -v brew >/dev/null 2>&1 || return 1

  local choice prefix
  choice="$(_deps_choose_option \
    "Docker is not installed. How would you like to set it up?" \
    1 \
    "orbstack|Install OrbStack via Homebrew (brew install --cask orbstack)" \
    "docker-desktop|Install Docker Desktop via Homebrew (brew install --cask docker)" \
    "colima|Install Colima + Docker CLI via Homebrew (brew install colima docker docker-compose docker-buildx)" \
    "cancel|Cancel (install Docker manually)")"

  case "$choice" in
    orbstack)
      _deps_log "Installing OrbStack with Homebrew..."
      brew install --cask orbstack >&2 || return 1
      prefix="$(brew --prefix 2>/dev/null || true)"
      [ -n "$prefix" ] && _deps_prepend_path "$prefix/bin"
      [ -d "${HOME}/.orbstack/bin" ] && _deps_prepend_path "${HOME}/.orbstack/bin"
      _deps_launch_macos_docker_runtime orbstack
      ;;
    docker-desktop)
      _deps_log "Installing Docker Desktop with Homebrew..."
      brew install --cask docker >&2 || return 1
      prefix="$(brew --prefix 2>/dev/null || true)"
      [ -n "$prefix" ] && _deps_prepend_path "$prefix/bin"
      local app_dir="${TAHOMA_DOCKER_APP_DIR:-/Applications}"
      [ -d "$app_dir/Docker.app/Contents/Resources/bin" ] && _deps_prepend_path "$app_dir/Docker.app/Contents/Resources/bin"
      _deps_launch_macos_docker_runtime docker-desktop
      ;;
    colima)
      _deps_log "Installing Colima and Docker CLI with Homebrew..."
      brew install colima docker docker-compose docker-buildx >&2 || return 1
      prefix="$(brew --prefix 2>/dev/null || true)"
      [ -n "$prefix" ] && _deps_prepend_path "$prefix/bin"
      _deps_link_brew_docker_plugins
      _deps_launch_macos_docker_runtime colima
      ;;
    *)
      return 1
      ;;
  esac
}

ensure_docker() {
  _deps_activate_docker_paths
  if ! command -v docker >/dev/null 2>&1; then
    local irc=0
    _deps_install_docker_macos_interactive || irc=$?
    if [ "$irc" -ne 0 ] || ! command -v docker >/dev/null 2>&1; then
      if [ "$irc" -ne 2 ]; then
        _deps_err "missing required command: docker"
        _deps_docker_install_guide
      fi
      return 1
    fi
  fi

  if ! docker info >/dev/null 2>&1; then
    local rc=0
    _deps_start_docker_macos || rc=$?
    if [ "$rc" -eq 1 ]; then
      _deps_err "Docker daemon is not running; start Docker and retry"
      return 1
    elif [ "$rc" -ne 0 ]; then
      return 1
    fi
  fi

  if ! docker compose version >/dev/null 2>&1; then
    _deps_err "'docker compose' plugin is required"
    return 1
  fi
}

ensure_docker_buildx() {
  ensure_docker || return 1
  if ! docker buildx version >/dev/null 2>&1; then
    _deps_err "'docker buildx' is required to build sandbox images"
    return 1
  fi
}

_deps_install_node_local() {
  ensure_curl || return 1
  command -v tar >/dev/null 2>&1 || { _deps_err "missing required command: tar (needed to install Node.js)"; return 1; }

  local os arch node_arch key expected_sha archive url tools_dir dest
  os="$(_deps_detect_os)" || { _deps_err "automatic Node.js setup is unsupported on $(uname -s); install Node ${TAHOMA_NODE_MIN_MAJOR}+ manually"; return 1; }
  arch="$(_deps_detect_arch)" || { _deps_err "automatic Node.js setup is unsupported on $(uname -m); install Node ${TAHOMA_NODE_MIN_MAJOR}+ manually"; return 1; }
  node_arch="$arch"
  [ "$node_arch" = "amd64" ] && node_arch="x64"
  key="${os}-${node_arch}"
  expected_sha="$(_deps_node_sha256 "$key")" || { _deps_err "no pinned Node.js ${TAHOMA_NODE_VERSION} archive for ${key}; install Node ${TAHOMA_NODE_MIN_MAJOR}+ manually"; return 1; }

  archive="node-v${TAHOMA_NODE_VERSION}-${key}.tar.gz"
  url="https://nodejs.org/dist/v${TAHOMA_NODE_VERSION}/${archive}"
  tools_dir="$(_deps_tools_dir)"
  dest="$(_deps_managed_node_dir)"

  _deps_log "Installing Node.js v${TAHOMA_NODE_VERSION} into ${dest}..."
  local rc=0
  (
    umask 022
    mkdir -p "$tools_dir" || exit 1
    tmp="$(mktemp -d "${tools_dir}/.node.tmp.XXXXXX")" || exit 1
    trap 'rm -rf "$tmp"' EXIT
    curl -fsSL --retry 3 --connect-timeout 15 -o "${tmp}/${archive}" "$url" || exit 1
    _deps_verify_sha256 "${tmp}/${archive}" "$expected_sha" || exit 1
    mkdir -p "${tmp}/extract" || exit 1
    tar -xzf "${tmp}/${archive}" -C "${tmp}/extract" || exit 1
    extracted="${tmp}/extract/node-v${TAHOMA_NODE_VERSION}-${key}"
    if [ ! -x "${extracted}/bin/node" ] || [ ! -x "${extracted}/bin/npm" ]; then
      _deps_err "extracted Node.js archive is missing bin/node or bin/npm"
      exit 1
    fi
    if [ ! -d "$dest" ]; then
      mv "$extracted" "$dest" 2>/dev/null || [ -d "$dest" ] || exit 1
    fi
  ) || rc=$?
  [ "$rc" -eq 0 ] || return "$rc"

  _deps_prepend_path "$dest/bin"
  if ! _deps_node_ok; then
    _deps_err "installed Node.js at ${dest} failed verification"
    return 1
  fi
  _deps_log "Node.js $(node -v) is ready (${dest})."
}

_deps_install_node_brew() {
  local prefix
  _deps_log "Installing Node.js with Homebrew..."
  if brew list --formula node >/dev/null 2>&1; then
    brew upgrade node >&2 || true
  else
    brew install node >&2 || return 1
  fi
  prefix="$(brew --prefix node 2>/dev/null || true)"
  [ -n "$prefix" ] && _deps_prepend_path "$prefix/bin"
  prefix="$(brew --prefix 2>/dev/null || true)"
  [ -n "$prefix" ] && _deps_prepend_path "$prefix/bin"
  if ! _deps_node_ok; then
    _deps_err "Homebrew installed Node $(node -v 2>/dev/null || echo unknown), but Node ${TAHOMA_NODE_MIN_MAJOR}+ is required"
    return 1
  fi
  _deps_log "Node.js $(node -v) is ready (Homebrew)."
}

_deps_install_go_local() {
  ensure_curl || return 1
  command -v tar >/dev/null 2>&1 || { _deps_err "missing required command: tar (needed to install Go)"; return 1; }

  local os arch key expected_sha archive url tools_dir dest
  os="$(_deps_detect_os)" || { _deps_err "automatic Go setup is unsupported on $(uname -s); install Go ${TAHOMA_GO_VERSION}+ manually"; return 1; }
  arch="$(_deps_detect_arch)" || { _deps_err "automatic Go setup is unsupported on $(uname -m); install Go ${TAHOMA_GO_VERSION}+ manually"; return 1; }
  key="${os}-${arch}"
  expected_sha="$(_deps_go_sha256 "$key")" || { _deps_err "no pinned Go ${TAHOMA_GO_VERSION} archive for ${key}; install Go ${TAHOMA_GO_VERSION}+ manually"; return 1; }

  archive="go${TAHOMA_GO_VERSION}.${key}.tar.gz"
  url="https://dl.google.com/go/${archive}"
  tools_dir="$(_deps_tools_dir)"
  dest="$(_deps_managed_go_dir)"

  _deps_log "Installing Go ${TAHOMA_GO_VERSION} into ${dest}..."
  local rc=0
  (
    umask 022
    mkdir -p "$tools_dir" || exit 1
    tmp="$(mktemp -d "${tools_dir}/.go.tmp.XXXXXX")" || exit 1
    trap 'rm -rf "$tmp"' EXIT
    curl -fsSL --retry 3 --connect-timeout 15 -o "${tmp}/${archive}" "$url" || exit 1
    _deps_verify_sha256 "${tmp}/${archive}" "$expected_sha" || exit 1
    mkdir -p "${tmp}/extract" || exit 1
    tar -xzf "${tmp}/${archive}" -C "${tmp}/extract" || exit 1
    extracted="${tmp}/extract/go"
    if [ ! -x "${extracted}/bin/go" ]; then
      _deps_err "extracted Go archive is missing bin/go"
      exit 1
    fi
    if [ ! -d "$dest" ]; then
      mv "$extracted" "$dest" 2>/dev/null || [ -d "$dest" ] || exit 1
    fi
  ) || rc=$?
  [ "$rc" -eq 0 ] || return "$rc"

  unset GOROOT
  _deps_prepend_path "$dest/bin"
  if ! _deps_go_ok; then
    _deps_err "installed Go at ${dest} failed verification"
    return 1
  fi
  _deps_log "$(GOTOOLCHAIN=local go version) is ready (${dest})."
}

_deps_install_go_brew() {
  local prefix
  _deps_log "Installing Go with Homebrew..."
  if brew list --formula go >/dev/null 2>&1; then
    brew upgrade go >&2 || true
  else
    brew install go >&2 || return 1
  fi
  unset GOROOT
  prefix="$(brew --prefix go 2>/dev/null || true)"
  [ -n "$prefix" ] && _deps_prepend_path "$prefix/bin"
  prefix="$(brew --prefix 2>/dev/null || true)"
  [ -n "$prefix" ] && _deps_prepend_path "$prefix/bin"
  if ! _deps_go_ok; then
    _deps_err "Homebrew installed $(GOTOOLCHAIN=local go version 2>/dev/null || echo 'Go'), but Go ${TAHOMA_GO_VERSION}+ is required"
    return 1
  fi
  _deps_log "$(GOTOOLCHAIN=local go version) is ready (Homebrew)."
}

check_tool_installable() {
  local tool="$1"
  case "$tool" in
    node)
      _deps_node_ok && return 0
      _deps_node_bin_ok "$(_deps_managed_node_dir)/bin" && return 0
      _deps_activate_mise_tool node 0 && return 0
      if [ "${TAHOMA_NO_AUTO_INSTALL:-0}" = "1" ]; then
        _deps_err "Node.js ${TAHOMA_NODE_MIN_MAJOR}+ is required and TAHOMA_NO_AUTO_INSTALL=1 is set"
        return 1
      fi
      _deps_has_mise_config && return 0
      _deps_can_download_node && return 0
      if _deps_is_interactive && command -v brew >/dev/null 2>&1; then
        return 0
      fi
      _deps_err "cannot automatically install Node.js ${TAHOMA_NODE_MIN_MAJOR}+ on this system; install Node ${TAHOMA_NODE_MIN_MAJOR}+ manually and retry"
      return 1
      ;;
    go)
      _deps_go_ok && return 0
      _deps_go_bin_ok "$(_deps_managed_go_dir)/bin" && return 0
      _deps_activate_mise_tool go 0 && return 0
      if [ "${TAHOMA_NO_AUTO_INSTALL:-0}" = "1" ]; then
        _deps_err "Go ${TAHOMA_GO_VERSION}+ is required and TAHOMA_NO_AUTO_INSTALL=1 is set"
        return 1
      fi
      _deps_has_mise_config && return 0
      _deps_can_download_go && return 0
      if _deps_is_interactive && command -v brew >/dev/null 2>&1; then
        return 0
      fi
      _deps_err "cannot automatically install Go ${TAHOMA_GO_VERSION}+ on this system; install Go ${TAHOMA_GO_VERSION}+ manually and retry"
      return 1
      ;;
    *)
      _deps_err "unknown dependency: $tool"
      return 1
      ;;
  esac
}

ensure_node() {
  if _deps_node_ok; then
    return 0
  fi

  local dest
  dest="$(_deps_managed_node_dir)"
  if _deps_node_bin_ok "$dest/bin"; then
    _deps_prepend_path "$dest/bin"
    return 0
  fi

  if _deps_activate_mise_tool node 0; then
    return 0
  fi

  if [ "${TAHOMA_NO_AUTO_INSTALL:-0}" = "1" ]; then
    if command -v node >/dev/null 2>&1; then
      _deps_err "Node.js ${TAHOMA_NODE_MIN_MAJOR}+ is required (found $(node -v 2>/dev/null || echo unknown)) and TAHOMA_NO_AUTO_INSTALL=1 is set"
    else
      _deps_err "missing required command: node (Node ${TAHOMA_NODE_MIN_MAJOR}+ required; TAHOMA_NO_AUTO_INSTALL=1 is set)"
    fi
    return 1
  fi

  if _deps_is_interactive; then
    local opts=() header
    if command -v node >/dev/null 2>&1; then
      header="Node.js ${TAHOMA_NODE_MIN_MAJOR}+ is required (found $(node -v 2>/dev/null || echo unknown)). How would you like to set it up?"
    else
      header="Node.js ${TAHOMA_NODE_MIN_MAJOR}+ is not installed. How would you like to set it up?"
    fi
    if _deps_has_mise_config; then
      opts+=("mise|Install with mise (Node v${TAHOMA_NODE_VERSION} from mise.toml)")
    fi
    if _deps_can_download_node; then
      opts+=("local|Install repo-local into ${dest} (official SHA-256-verified archive, no sudo)")
    fi
    if command -v brew >/dev/null 2>&1; then
      opts+=("brew|Install globally with Homebrew (brew install/upgrade node)")
    fi
    if [ "${#opts[@]}" -eq 0 ]; then
      _deps_err "Node.js ${TAHOMA_NODE_MIN_MAJOR}+ is required; install it manually and retry"
      return 1
    fi
    opts+=("cancel|Cancel (install Node ${TAHOMA_NODE_MIN_MAJOR}+ manually)")

    local choice
    choice="$(_deps_choose_option "$header" 1 "${opts[@]}")"
    case "$choice" in
      mise)
        _deps_activate_mise_tool node 1 && return 0
        _deps_err "mise failed to install Node.js ${TAHOMA_NODE_VERSION}"
        return 1
        ;;
      local)
        _deps_install_node_local
        return $?
        ;;
      brew)
        _deps_install_node_brew
        return $?
        ;;
      *)
        _deps_err "Node.js ${TAHOMA_NODE_MIN_MAJOR}+ setup canceled; install Node ${TAHOMA_NODE_MIN_MAJOR}+ manually and retry"
        return 1
        ;;
    esac
  fi

  if _deps_has_mise_config; then
    if _deps_activate_mise_tool node 1; then
      return 0
    fi
    _deps_warn "mise failed to install Node.js; falling back to direct download"
  fi
  _deps_install_node_local
}

ensure_go() {
  if _deps_go_ok; then
    return 0
  fi

  local dest
  dest="$(_deps_managed_go_dir)"
  if _deps_go_bin_ok "$dest/bin"; then
    unset GOROOT
    _deps_prepend_path "$dest/bin"
    return 0
  fi

  if _deps_activate_mise_tool go 0; then
    return 0
  fi

  if [ "${TAHOMA_NO_AUTO_INSTALL:-0}" = "1" ]; then
    if command -v go >/dev/null 2>&1; then
      _deps_err "Go ${TAHOMA_GO_VERSION}+ is required (found $(GOTOOLCHAIN=local go version 2>/dev/null || echo unknown)) and TAHOMA_NO_AUTO_INSTALL=1 is set"
    else
      _deps_err "missing required command: go (Go ${TAHOMA_GO_VERSION}+ required; TAHOMA_NO_AUTO_INSTALL=1 is set)"
    fi
    return 1
  fi

  if _deps_is_interactive; then
    local opts=() header
    if command -v go >/dev/null 2>&1; then
      header="Go ${TAHOMA_GO_VERSION}+ is required (found $(GOTOOLCHAIN=local go version 2>/dev/null || echo unknown)). How would you like to set it up?"
    else
      header="Go ${TAHOMA_GO_VERSION}+ is not installed. How would you like to set it up?"
    fi
    if _deps_has_mise_config; then
      opts+=("mise|Install with mise (Go ${TAHOMA_GO_VERSION} from mise.toml)")
    fi
    if _deps_can_download_go; then
      opts+=("local|Install repo-local into ${dest} (official SHA-256-verified archive, no sudo)")
    fi
    if command -v brew >/dev/null 2>&1; then
      opts+=("brew|Install globally with Homebrew (brew install/upgrade go)")
    fi
    if [ "${#opts[@]}" -eq 0 ]; then
      _deps_err "Go ${TAHOMA_GO_VERSION}+ is required; install it manually and retry"
      return 1
    fi
    opts+=("cancel|Cancel (install Go ${TAHOMA_GO_VERSION}+ manually)")

    local choice
    choice="$(_deps_choose_option "$header" 1 "${opts[@]}")"
    case "$choice" in
      mise)
        _deps_activate_mise_tool go 1 && return 0
        _deps_err "mise failed to install Go ${TAHOMA_GO_VERSION}"
        return 1
        ;;
      local)
        _deps_install_go_local
        return $?
        ;;
      brew)
        _deps_install_go_brew
        return $?
        ;;
      *)
        _deps_err "Go ${TAHOMA_GO_VERSION}+ setup canceled; install Go ${TAHOMA_GO_VERSION}+ manually and retry"
        return 1
        ;;
    esac
  fi

  if _deps_has_mise_config; then
    if _deps_activate_mise_tool go 1; then
      return 0
    fi
    _deps_warn "mise failed to install Go; falling back to direct download"
  fi
  _deps_install_go_local
}

ensure_deps() {
  if [ "$#" -eq 0 ]; then
    set -- docker go node
  fi
  local dep
  for dep in "$@"; do
    case "$dep" in
      docker) ensure_docker || return 1 ;;
      buildx|docker-buildx) ensure_docker_buildx || return 1 ;;
      curl) ensure_curl || return 1 ;;
      go) ensure_go || return 1 ;;
      node) ensure_node || return 1 ;;
      *)
        _deps_err "unknown dependency: $dep"
        return 1
        ;;
    esac
  done
}

if [ "${BASH_SOURCE[0]:-}" = "$0" ]; then
  set -euo pipefail
  ensure_deps "$@"
fi
