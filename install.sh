#!/usr/bin/env bash
# WhatsApp MCP — native installer (no Docker).
#
# Usage:
#   ./install.sh                # detect missing deps, prompt for install
#   ./install.sh --yes          # install everything without prompts
#   ./install.sh --skip-mcp     # do not wire Claude Desktop config
#   ./install.sh --skip-build   # do not rebuild the bridge
#
# What it does:
#   1. Check for Go, uv, ffmpeg. Offer to install missing ones via Homebrew
#      on macOS, or apt/dnf on Linux. uv falls back to the official curl|sh.
#   2. uv sync the MCP server.
#   3. Build the bridge (go build) so the first run is fast.
#   4. Wire Claude Desktop config (unless --skip-mcp).
#   5. Print "what's next" steps with absolute paths.

set -euo pipefail

YES=0
SKIP_MCP=0
SKIP_BUILD=0
for arg in "$@"; do
  case "$arg" in
    --yes|-y) YES=1 ;;
    --skip-mcp) SKIP_MCP=1 ;;
    --skip-build) SKIP_BUILD=1 ;;
    -h|--help)
      sed -n '2,/^set -euo pipefail/p' "$0" | sed 's/^# \{0,1\}//' | head -n -1
      exit 0
      ;;
    *) echo "Unknown flag: $arg" >&2; exit 2 ;;
  esac
done

REPO_ROOT="$(cd "$(dirname "$0")" && pwd)"
PLATFORM="$(uname -s)"
ARCH="$(uname -m)"

say()  { printf '\033[1;36m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[!]\033[0m %s\n' "$*" >&2; }
err()  { printf '\033[1;31m[x]\033[0m %s\n' "$*" >&2; }

confirm() {
  local prompt="$1"
  if [[ $YES -eq 1 ]]; then return 0; fi
  read -r -p "$prompt [y/N] " ans
  [[ "$ans" =~ ^[Yy]$ ]]
}

has() { command -v "$1" >/dev/null 2>&1; }

install_brew() {
  if has brew; then return; fi
  if [[ "$PLATFORM" != "Darwin" ]]; then return; fi
  if confirm "Homebrew is not installed. Install it now?"; then
    /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"
  fi
}

install_go() {
  if has go; then return; fi
  say "Go is not installed."
  if [[ "$PLATFORM" == "Darwin" ]]; then
    install_brew
    if has brew && confirm "Install Go via Homebrew?"; then brew install go; fi
  elif [[ "$PLATFORM" == "Linux" ]]; then
    if has apt-get && confirm "Install Go via apt-get?"; then sudo apt-get update && sudo apt-get install -y golang-go; fi
    if has dnf && confirm "Install Go via dnf?"; then sudo dnf install -y golang; fi
  fi
  if ! has go; then
    err "Go is still not installed. Install it manually from https://go.dev/dl/ and re-run."
    exit 1
  fi
}

install_uv() {
  if has uv; then return; fi
  say "uv is not installed."
  if confirm "Install uv via the official installer?"; then
    curl -LsSf https://astral.sh/uv/install.sh | sh
    export PATH="$HOME/.local/bin:$PATH"
  fi
  if ! has uv; then
    err "uv is still not installed. See https://docs.astral.sh/uv/. Re-run after installing."
    exit 1
  fi
}

install_ffmpeg() {
  if has ffmpeg; then return; fi
  say "ffmpeg is optional (only needed to send non-Opus audio as voice messages)."
  if [[ "$PLATFORM" == "Darwin" ]]; then
    install_brew
    if has brew && confirm "Install ffmpeg via Homebrew?"; then brew install ffmpeg; fi
  elif [[ "$PLATFORM" == "Linux" ]]; then
    if has apt-get && confirm "Install ffmpeg via apt-get?"; then sudo apt-get update && sudo apt-get install -y ffmpeg; fi
    if has dnf && confirm "Install ffmpeg via dnf?"; then sudo dnf install -y ffmpeg; fi
  fi
}

say "Platform: $PLATFORM $ARCH"
say "Repo root: $REPO_ROOT"

install_go
install_uv
install_ffmpeg

say "Syncing Python dependencies for the MCP server..."
( cd "$REPO_ROOT/whatsapp-mcp-server" && uv sync )

if [[ $SKIP_BUILD -eq 0 ]]; then
  say "Building the WhatsApp bridge..."
  ( cd "$REPO_ROOT/whatsapp-bridge" && go mod tidy && go build -o whatsapp-bridge . )
  say "Built: $REPO_ROOT/whatsapp-bridge/whatsapp-bridge"
fi

if [[ ! -f "$REPO_ROOT/.env" ]]; then
  if confirm ".env not found. Copy .env.example to .env?"; then
    cp "$REPO_ROOT/.env.example" "$REPO_ROOT/.env"
    say "Created $REPO_ROOT/.env — edit it before you ship to production."
  fi
fi

if [[ $SKIP_MCP -eq 0 ]]; then
  say "Wiring Claude Desktop MCP config..."
  if uv --directory "$REPO_ROOT/whatsapp-mcp-server" run python "$REPO_ROOT/scripts/install_mcp.py" \
       --repo-root "$REPO_ROOT" \
       --client claude; then
    say "Claude Desktop config wired."
  else
    warn "MCP wiring failed (non-fatal). You can run scripts/install_mcp.py manually, or edit the Claude Desktop config by hand."
  fi
fi

cat <<EOF

\033[1;32mDone.\033[0m Next steps:

  1. Start the bridge:
       cd $REPO_ROOT/whatsapp-bridge && ./whatsapp-bridge
       (Scan the QR code with your WhatsApp mobile app to link your personal account.)

  2. Open the admin panel at http://localhost:8080/admin
       Default credentials: admin / changeme   (change ADMIN_USER and ADMIN_PASS in .env)
       Add a WhatsApp Business tenant if you want Cloud API Calling features.

  3. Restart Claude Desktop. You should see 'whatsapp' in your MCP servers list.

  Need a public tunnel for webhooks? Either install cloudflared / ngrok manually,
  or run the Docker Compose tunnel profile:  docker compose --profile tunnel up

EOF
