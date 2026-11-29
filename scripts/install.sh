#!/bin/bash
# Anvil Mesh Node — One-liner installer
#
# Secure install (pinned to a release tag):
#   curl -fsSL https://raw.githubusercontent.com/BSVanon/Anvil/v3.7.0/scripts/install.sh | sudo bash
#
# Latest (follows main — less secure, but always current):
#   curl -fsSL https://raw.githubusercontent.com/BSVanon/Anvil/main/scripts/install.sh | sudo bash
#
# Supply chain security:
#   - Script is served from GitHub (not VPS) — immutable at tagged commits
#   - Binary is downloaded from GitHub Releases
#   - SHA256 checksum is verified against checksums.txt from the same release
#   - All source code is public at https://github.com/BSVanon/Anvil
#
# Requirements: Linux (amd64 or arm64), root/sudo, ~50MB disk
#
# Unattended (no terminal — cron, cloud-init, a provisioning tool):
# set ANVIL_UNATTENDED=1 and answer every question with its environment
# variable; see the Install section of README.md for the full list and
# a worked example.

set -euo pipefail

ANVIL_VERSION="${ANVIL_VERSION:-latest}"
ANVIL_REPO="BSVanon/Anvil"
INSTALL_DIR="/opt/anvil"
SEED_PEER="${ANVIL_SEED:-wss://anvil.sendbsv.com/mesh}"
NODE_NAME="${ANVIL_NAME:-}"
API_PORT="9333"
CONFIG_FILE="/etc/anvil/node-a.toml"

# Unattended mode: no question is ever read from a prompt. Every answer
# must already be in the environment; a missing one exits non-zero,
# naming it. See the Install section of README.md.
UNATTENDED=0
if [ "${ANVIL_UNATTENDED:-}" = "1" ]; then
  UNATTENDED=1
fi

# ── Test-only overrides — never set these for a real install ──
# A test harness sets ANVIL_INSTALL_TEST_ROOT so the fresh-install flow
# can run end to end without root and without touching /opt or /etc.
# Unset, both paths below are exactly today's fixed values.
if [ -n "${ANVIL_INSTALL_TEST_ROOT:-}" ]; then
  INSTALL_DIR="${ANVIL_INSTALL_TEST_ROOT}/opt-anvil"
  CONFIG_FILE="${ANVIL_INSTALL_TEST_ROOT}/etc-anvil/node-a.toml"
fi

# ── Colors & formatting ──
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
DIM='\033[2m'
NC='\033[0m'

pause_msg() {
  if [ "$UNATTENDED" -eq 1 ]; then
    return 0
  fi
  echo ""
  echo -e "  ${DIM}press enter to continue...${NC}"
  read -r < /dev/tty
}

# True (exit 0) when a controlling terminal can be opened for reading.
# Piping the script into bash (curl ... | bash) still leaves this true
# on an interactive box — stdin carries the script, not operator input,
# which is exactly why the prompts above read from /dev/tty instead of
# stdin. This is false only when there is no controlling terminal at
# all: cron, a systemd unit, CI, or a detached session.
have_tty() {
  ( : < /dev/tty ) 2>/dev/null
}

# clear(1) can fail (e.g. TERM unset, common with no controlling
# terminal) — under `set -e` that would kill the script on the very
# first screen. Never let a cosmetic screen-clear abort the install.
clear_screen() {
  clear 2>/dev/null || true
}

# ── Detect architecture ──
ARCH=$(uname -m)
case "$ARCH" in
  x86_64)  BINARY="anvil-linux-amd64" ;;
  aarch64) BINARY="anvil-linux-arm64" ;;
  *)
    echo -e "${RED}Error: unsupported architecture $ARCH (need x86_64 or aarch64)${NC}"
    exit 1
    ;;
esac

# ── Check root ── (skipped under the test-only override above)
if [ -z "${ANVIL_INSTALL_TEST_ROOT:-}" ] && [ "$(id -u)" -ne 0 ]; then
  echo -e "${RED}Error: run with sudo or as root${NC}"
  echo "  curl -fsSL https://raw.githubusercontent.com/${ANVIL_REPO}/main/scripts/install.sh | sudo bash"
  exit 1
fi

# ── Check sha256sum available ──
if ! command -v sha256sum &>/dev/null; then
  echo -e "${RED}Error: sha256sum required for binary verification${NC}"
  exit 1
fi

# ══════════════════════════════════════════════════════════════
# Upgrade-mode detection
#
# If a config file already exists, this is an upgrade rather than a
# fresh install. We MUST NOT run the deploy step (it would regenerate
# the operator's identity WIF, destroying access to their funded
# wallet). Instead we run a streamlined download → verify → swap →
# restart → doctor flow.
#
# Why this branch lives here: third-party operators on v2.2.x or
# earlier hit a chicken-and-egg with `sudo anvil upgrade` — their
# old upgrade.go binary predates the v2.3.0+ auto-doctor step, so
# upgrading from those versions to v3 leaves the SQLite/PrivateTmp +
# systemd-hook gaps unresolved. This install.sh branch invokes the
# NEW v3 binary's `anvil doctor --yes` post-swap, which contains the
# auto-migrate + PrivateTmp + ExecStartPre self-heal logic. So a
# single one-liner works for any starting version:
#
#   curl -fsSL https://anvil.sendbsv.com/install | sudo bash
#
# ══════════════════════════════════════════════════════════════

if [ -f "$CONFIG_FILE" ]; then
  echo ""
  echo -e "  ${BOLD}━━━ Anvil Upgrade ━━━${NC}"
  echo ""
  echo -e "  Detected existing installation at ${DIM}${CONFIG_FILE}${NC}"
  echo -e "  Running upgrade flow (preserves identity, config, data)."
  echo ""

  # ── Detect existing services ──
  RUNNING_SERVICES=()
  for svc in anvil-a anvil-b; do
    if systemctl is-active "$svc" >/dev/null 2>&1; then
      RUNNING_SERVICES+=("$svc")
    fi
  done

  CURRENT_VERSION=""
  if [ -x "${INSTALL_DIR}/anvil" ]; then
    CURRENT_VERSION=$("${INSTALL_DIR}/anvil" --version 2>/dev/null | awk '{print $NF}' || echo "unknown")
  fi

  TARGET_VERSION="$ANVIL_VERSION"
  echo -e "  ${DIM}current:  ${CURRENT_VERSION:-unknown}${NC}"
  echo -e "  ${DIM}target:   ${TARGET_VERSION}${NC}"
  echo -e "  ${DIM}services: ${RUNNING_SERVICES[*]:-none running}${NC}"
  echo ""

  # ── Download binary + checksums.txt ──
  UPGRADE_TMP=$(mktemp /tmp/anvil-upgrade.XXXXXX)
  UPGRADE_CHK=$(mktemp /tmp/anvil-upgrade-checksums.XXXXXX)
  trap "rm -f $UPGRADE_TMP $UPGRADE_CHK" EXIT

  if [ "$TARGET_VERSION" = "latest" ]; then
    UPGRADE_BASE="https://github.com/${ANVIL_REPO}/releases/latest/download"
  else
    UPGRADE_BASE="https://github.com/${ANVIL_REPO}/releases/download/${TARGET_VERSION}"
  fi

  echo -e "  ${DIM}[1/5] Downloading ${BINARY}...${NC}"
  if command -v curl &>/dev/null; then
    curl -fsSL "${UPGRADE_BASE}/${BINARY}" -o "$UPGRADE_TMP"
    curl -fsSL "${UPGRADE_BASE}/checksums.txt" -o "$UPGRADE_CHK"
  elif command -v wget &>/dev/null; then
    wget -q "${UPGRADE_BASE}/${BINARY}" -O "$UPGRADE_TMP"
    wget -q "${UPGRADE_BASE}/checksums.txt" -O "$UPGRADE_CHK"
  else
    echo -e "  ${RED}Error: curl or wget required${NC}"
    exit 1
  fi

  # ── SHA256 verify ──
  EXPECTED_HASH=$(grep "${BINARY}" "$UPGRADE_CHK" | awk '{print $1}')
  if [ -z "$EXPECTED_HASH" ]; then
    echo -e "  ${RED}Error: no checksum for ${BINARY} in release${NC}"
    exit 1
  fi
  ACTUAL_HASH=$(sha256sum "$UPGRADE_TMP" | awk '{print $1}')
  if [ "$ACTUAL_HASH" != "$EXPECTED_HASH" ]; then
    echo -e "  ${RED}Error: SHA256 mismatch — binary may be tampered with${NC}"
    echo -e "  ${RED}  expected: ${EXPECTED_HASH}${NC}"
    echo -e "  ${RED}  got:      ${ACTUAL_HASH}${NC}"
    exit 1
  fi
  chmod 755 "$UPGRADE_TMP"
  echo -e "  ${GREEN}✓${NC} SHA256 verified (${DIM}${ACTUAL_HASH:0:16}...${NC})"

  # ── Stop services ──
  echo -e "  ${DIM}[2/5] Stopping services...${NC}"
  for svc in "${RUNNING_SERVICES[@]}"; do
    systemctl stop "$svc" 2>/dev/null || true
  done
  sleep 1

  # ── Backup + atomic swap ──
  echo -e "  ${DIM}[3/5] Installing binary (atomic swap)...${NC}"
  if [ -x "${INSTALL_DIR}/anvil" ]; then
    cp "${INSTALL_DIR}/anvil" "${INSTALL_DIR}/anvil.prev" 2>/dev/null || true
  fi
  cp "$UPGRADE_TMP" "${INSTALL_DIR}/anvil.new"
  chmod 755 "${INSTALL_DIR}/anvil.new"
  mv "${INSTALL_DIR}/anvil.new" "${INSTALL_DIR}/anvil"
  # Refresh /usr/local/bin/anvil symlink
  ln -sf "${INSTALL_DIR}/anvil" /usr/local/bin/anvil
  NEW_VERSION=$("${INSTALL_DIR}/anvil" --version 2>/dev/null | awk '{print $NF}' || echo "unknown")
  echo -e "  ${GREEN}✓${NC} Installed ${NEW_VERSION}"

  # ── Restart services ──
  echo -e "  ${DIM}[4/5] Restarting services...${NC}"
  for svc in "${RUNNING_SERVICES[@]}"; do
    systemctl start "$svc" 2>/dev/null || true
  done
  sleep 5

  # ── Run NEW binary's doctor for full self-heal ──
  # This is the load-bearing step for any v2.2.x or earlier operator:
  # the v3+ doctor auto-creates the PrivateTmp drop-in for SQLite,
  # wipes-and-rebuilds stale headers, and verifies the service comes
  # back up clean. Without this step, third-party operators on old
  # versions end up half-upgraded.
  echo -e "  ${DIM}[5/5] Running post-upgrade self-heal (anvil doctor --yes)...${NC}"
  echo ""
  "${INSTALL_DIR}/anvil" doctor --yes || {
    echo ""
    echo -e "  ${YELLOW}WARNING: doctor reported unresolved issues — see output above${NC}"
    echo -e "  ${DIM}Binary upgrade succeeded; manual follow-up may be needed.${NC}"
  }

  echo ""
  echo -e "  ${GREEN}${BOLD}Upgrade complete: ${CURRENT_VERSION:-unknown} → ${NEW_VERSION}${NC}"
  echo ""
  exit 0
fi

# ══════════════════════════════════════════════════════════════
# Unattended / no-tty gate (fresh-install path only — the upgrade
# flow above never reads a terminal, so it needs none of this).
# ══════════════════════════════════════════════════════════════

if [ "$UNATTENDED" -eq 1 ]; then
  # Every question from here on must already be answered by its
  # environment variable. Never read a prompt, never guess.
  if [ -z "${ANVIL_MODE:-}" ]; then
    echo -e "${RED}Error: ANVIL_UNATTENDED=1 requires ANVIL_MODE (standard or gateway)${NC}"
    exit 1
  fi
  if [ "$ANVIL_MODE" = "gateway" ] && [ -z "${ANVIL_API_HOST:-}" ]; then
    echo -e "${RED}Error: ANVIL_UNATTENDED=1 with ANVIL_MODE=gateway requires ANVIL_API_HOST${NC}"
    exit 1
  fi
elif ! have_tty; then
  echo -e "${RED}Error: no terminal to read from, and ANVIL_UNATTENDED is not set.${NC}"
  echo -e "${RED}Set ANVIL_UNATTENDED=1 and answer every question by environment${NC}"
  echo -e "${RED}variable: ANVIL_MODE=standard or ANVIL_MODE=gateway (gateway also${NC}"
  echo -e "${RED}needs ANVIL_API_HOST). See the Install section of README.md.${NC}"
  exit 1
fi

# ══════════════════════════════════════════════════════════════
# SCREEN 1: Welcome (fresh install path)
# ══════════════════════════════════════════════════════════════

clear_screen
echo ""
echo ""
cat << 'BANNER'
       ╔═══════════════════════════════════════════════════════╗
       ║                                                       ║
       ║              ▄▀█ █▄░█ █░█ █ █░░                      ║
       ║              █▀█ █░▀█ ▀▄▀ █ █▄▄                      ║
       ║                                                       ║
       ║          BSV SPV Node · x402 Payments · Mesh          ║
       ║                                                       ║
       ╚═══════════════════════════════════════════════════════╝
BANNER
echo ""
echo ""
echo -e "  Welcome. This script will turn this machine into an"
echo -e "  Anvil mesh node in about 3 minutes."
echo ""
echo -e "  ${DIM}What happens next:${NC}"
echo ""
echo -e "    ${GREEN}▸${NC} Download the Anvil binary (with checksum verification)"
echo -e "    ${GREEN}▸${NC} Generate your node's unique identity"
echo -e "    ${GREEN}▸${NC} Sync BSV block headers"
echo -e "    ${GREEN}▸${NC} Show your wallet address to fund"
echo ""
echo -e "  ${DIM}You will need about 1,000,000 satoshis (~\$0.50 USD)${NC}"
echo -e "  ${DIM}to fund the node's wallet. Have a BSV wallet ready.${NC}"
echo ""

pause_msg

# ══════════════════════════════════════════════════════════════
# SCREEN 1b: Node type
#
# Non-interactive: set ANVIL_MODE=gateway before piping into this
# script (optionally with ANVIL_API_HOST, ANVIL_GATEWAY_PEERS,
# ANVIL_ACME_ACCEPT_TOS and ANVIL_ACME_EMAIL) and
# this whole screen is skipped — nothing here ever reads a prompt once
# ANVIL_MODE is already set.
# ══════════════════════════════════════════════════════════════

NODE_MODE="${ANVIL_MODE:-}"
GATEWAY_API_HOST="${ANVIL_API_HOST:-}"
GATEWAY_PEERS="${ANVIL_GATEWAY_PEERS:-}"
GATEWAY_ACME_ACCEPT_TOS="${ANVIL_ACME_ACCEPT_TOS:-}"
GATEWAY_ACME_EMAIL="${ANVIL_ACME_EMAIL:-}"

if [ -z "$NODE_MODE" ]; then
  clear_screen
  echo ""
  echo ""
  echo -e "  ${BOLD}Node type:${NC}"
  echo ""
  echo -e "    ${GREEN}1)${NC} Standard ${DIM}(default)${NC}"
  echo -e "    ${GREEN}2)${NC} Gateway"
  echo ""
  printf "  %bChoice [1]: %b" "${BOLD}" "${NC}"
  read -r NODE_TYPE_CHOICE < /dev/tty || NODE_TYPE_CHOICE=""
  case "$NODE_TYPE_CHOICE" in
    2) NODE_MODE="gateway" ;;
    *) NODE_MODE="standard" ;;
  esac
  if [ "$NODE_MODE" = "gateway" ] && [ -z "$GATEWAY_API_HOST" ]; then
    echo ""
    printf "  %bGateway API host (the domain or IP this node will be reached at): %b" "${BOLD}" "${NC}"
    read -r GATEWAY_API_HOST < /dev/tty || GATEWAY_API_HOST=""
  fi
fi

if [ "$NODE_MODE" != "standard" ] && [ "$NODE_MODE" != "gateway" ]; then
  echo -e "${RED}Error: ANVIL_MODE must be standard or gateway (got: ${NODE_MODE})${NC}"
  exit 1
fi
if [ "$NODE_MODE" = "gateway" ] && [ -z "$GATEWAY_API_HOST" ]; then
  echo -e "${RED}Error: gateway mode needs an API host (ANVIL_API_HOST, or answer the prompt above)${NC}"
  exit 1
fi
if [ "$NODE_MODE" != "gateway" ] && { [ -n "$GATEWAY_ACME_ACCEPT_TOS" ] || [ -n "$GATEWAY_ACME_EMAIL" ]; }; then
  echo -e "${RED}Error: ANVIL_ACME_ACCEPT_TOS and ANVIL_ACME_EMAIL require ANVIL_MODE=gateway${NC}"
  exit 1
fi

# ══════════════════════════════════════════════════════════════
# SCREEN 2: Download + Verify + Install
# ══════════════════════════════════════════════════════════════

clear_screen
echo ""
echo ""
echo -e "  ${BOLD}━━━ STEP 1 of 4: Installing Anvil ━━━${NC}"
echo ""
echo ""
echo -e "  ${DIM}Downloading binary for ${ARCH}...${NC}"
echo ""

TMPBIN=$(mktemp /tmp/anvil-install.XXXXXX)
TMPCHK=$(mktemp /tmp/anvil-checksums.XXXXXX)
trap "rm -f $TMPBIN $TMPCHK" EXIT

# Allow local binary for testing: ANVIL_LOCAL_BINARY=/path/to/anvil
if [ -n "${ANVIL_LOCAL_BINARY:-}" ] && [ -f "$ANVIL_LOCAL_BINARY" ]; then
  cp "$ANVIL_LOCAL_BINARY" "$TMPBIN"
  echo -e "    ${DIM}(using local binary: ${ANVIL_LOCAL_BINARY} — checksum skip)${NC}"
else
  if [ "$ANVIL_VERSION" = "latest" ]; then
    RELEASE_BASE="https://github.com/${ANVIL_REPO}/releases/latest/download"
  else
    RELEASE_BASE="https://github.com/${ANVIL_REPO}/releases/download/${ANVIL_VERSION}"
  fi

  DOWNLOAD_URL="${RELEASE_BASE}/${BINARY}"
  CHECKSUM_URL="${RELEASE_BASE}/checksums.txt"

  if command -v curl &>/dev/null; then
    curl -fsSL "$DOWNLOAD_URL" -o "$TMPBIN"
    curl -fsSL "$CHECKSUM_URL" -o "$TMPCHK"
  elif command -v wget &>/dev/null; then
    wget -q "$DOWNLOAD_URL" -O "$TMPBIN"
    wget -q "$CHECKSUM_URL" -O "$TMPCHK"
  else
    echo -e "  ${RED}Error: curl or wget required${NC}"
    exit 1
  fi

  # ── Verify SHA256 checksum ──
  EXPECTED=$(grep "${BINARY}" "$TMPCHK" | awk '{print $1}')
  if [ -z "$EXPECTED" ]; then
    echo -e "  ${RED}Error: no checksum found for ${BINARY} in checksums.txt${NC}"
    echo -e "  ${DIM}This could mean the release is incomplete or tampered with.${NC}"
    exit 1
  fi

  ACTUAL=$(sha256sum "$TMPBIN" | awk '{print $1}')
  if [ "$ACTUAL" != "$EXPECTED" ]; then
    echo -e "  ${RED}Error: SHA256 checksum mismatch!${NC}"
    echo -e "  ${RED}  Expected: ${EXPECTED}${NC}"
    echo -e "  ${RED}  Got:      ${ACTUAL}${NC}"
    echo ""
    echo -e "  ${RED}The binary may have been tampered with. Aborting.${NC}"
    exit 1
  fi

  echo -e "    ${GREEN}✓${NC} SHA256 verified: ${DIM}${ACTUAL:0:16}...${NC}"
fi
chmod 755 "$TMPBIN"

# Stop any running instance before overwriting
systemctl stop anvil-a 2>/dev/null || true
systemctl stop anvil-b 2>/dev/null || true
sleep 1

mkdir -p "$INSTALL_DIR"
cp "$TMPBIN" "${INSTALL_DIR}/anvil"
chmod 755 "${INSTALL_DIR}/anvil"

echo -e "    ${GREEN}✓${NC} Binary downloaded and installed"
echo ""

# ══════════════════════════════════════════════════════════════
# SCREEN 2b: Deploy (identity, config, systemd)
# ══════════════════════════════════════════════════════════════

echo -e "  ${DIM}Generating identity and configuring services...${NC}"
echo ""

# An array, not a flat string: deploy is invoked below as
# "${DEPLOY_ARGS[@]}", so each value here reaches deploy as exactly one
# argument no matter what it contains — unlike a flat string expanded
# unquoted, which word-splits on any space in GATEWAY_API_HOST,
# GATEWAY_PEERS, SEED_PEER or NODE_NAME.
DEPLOY_ARGS=(--nodes a --skip-health)
if [ "$NODE_MODE" = "gateway" ]; then
  # Gateway mode never uses the default public mesh seed — it peers only
  # with the gateways named in GATEWAY_PEERS (added now, or later via
  # `anvil gateway peer add`).
  DEPLOY_ARGS+=(--mode gateway --api-host "$GATEWAY_API_HOST")
  if [ -n "$GATEWAY_PEERS" ]; then
    DEPLOY_ARGS+=(--gateway-peers "$GATEWAY_PEERS")
  fi
  if [ -n "$GATEWAY_ACME_ACCEPT_TOS" ]; then
    DEPLOY_ARGS+=(--acme-accept-tos="$GATEWAY_ACME_ACCEPT_TOS")
  fi
  if [ -n "$GATEWAY_ACME_EMAIL" ]; then
    DEPLOY_ARGS+=(--acme-email "$GATEWAY_ACME_EMAIL")
  fi
elif [ -n "$SEED_PEER" ]; then
  DEPLOY_ARGS+=(--seed "$SEED_PEER")
fi
if [ -n "$NODE_NAME" ]; then
  DEPLOY_ARGS+=(--name "$NODE_NAME")
fi

"$TMPBIN" deploy "${DEPLOY_ARGS[@]}" >/dev/null 2>&1

echo -e "    ${GREEN}✓${NC} Identity generated"
echo -e "    ${GREEN}✓${NC} Config written to /etc/anvil/"
echo -e "    ${GREEN}✓${NC} Systemd service created and started"
echo ""
echo ""
echo -e "  ${GREEN}${BOLD}  Installation complete.${NC}"
echo ""

sleep 2

# ══════════════════════════════════════════════════════════════
# SCREEN 3: Identity — SAVE THIS
# ══════════════════════════════════════════════════════════════

# Get node info
NODE_INFO=$("${INSTALL_DIR}/anvil" info -config "$CONFIG_FILE" -json 2>/dev/null || echo "")

IDENTITY=""
WALLET_ADDR=""

if [ -n "$NODE_INFO" ]; then
  IDENTITY=$(echo "$NODE_INFO" | python3 -c "import sys,json; print(json.load(sys.stdin).get('identity_key',''))" 2>/dev/null || echo "")
  WALLET_ADDR=$(echo "$NODE_INFO" | python3 -c "import sys,json; print(json.load(sys.stdin).get('address',''))" 2>/dev/null || echo "")
fi

# Path to the identity env file (node-a.toml -> node-a.env). We deliberately do
# NOT print the WIF on screen — it must not land in terminal scrollback / logs.
# The operator views + backs it up with `sudo cat` instead.
ENV_FILE="${CONFIG_FILE%.toml}.env"

clear_screen
echo ""
echo ""
echo -e "  ${BOLD}━━━ STEP 2 of 4: Your Node Identity ━━━${NC}"
echo ""
echo ""
echo -e "  ${RED}${BOLD}  ╔════════════════════════════════════════════════════╗${NC}"
echo -e "  ${RED}${BOLD}  ║                                                    ║${NC}"
echo -e "  ${RED}${BOLD}  ║   BACK UP THIS PRIVATE KEY NOW.                    ║${NC}"
echo -e "  ${RED}${BOLD}  ║   It is your node's identity.                      ║${NC}"
echo -e "  ${RED}${BOLD}  ║                                                    ║${NC}"
echo -e "  ${RED}${BOLD}  ╚════════════════════════════════════════════════════╝${NC}"
echo ""
echo ""
echo -e "  ${BOLD}Your private key (WIF) is saved on this server in:${NC}"
echo ""
echo -e "    ${CYAN}${ENV_FILE}${NC}"
echo ""
echo -e "  ${DIM}The node reads it from there on every start. To view it and save${NC}"
echo -e "  ${DIM}a copy somewhere safe (password manager or an offline note), run:${NC}"
echo ""
echo -e "    ${CYAN}sudo cat ${ENV_FILE}${NC}"
echo ""
echo -e "  ${DIM}If that file is ever lost and you have no backup, the identity${NC}"
echo -e "  ${DIM}cannot be recovered.${NC}"
echo ""
if [ -n "$IDENTITY" ]; then
  echo -e "  ${DIM}Public identity: ${IDENTITY}${NC}"
  echo ""
fi
echo ""
if [ "$UNATTENDED" -eq 1 ]; then
  echo -e "  ${YELLOW}Unattended mode: continuing without waiting for acknowledgement.${NC}"
  echo -e "  ${YELLOW}Back up ${ENV_FILE} now.${NC}"
  echo ""
else
  # Require an explicit acknowledgement that the key is backed up before
  # moving on — the old flow let people press enter without ever seeing
  # the key.
  while true; do
    printf "  %bType SAVED once you have backed up your key: %b" "${BOLD}" "${NC}"
    read -r _ack < /dev/tty || break
    case "$_ack" in
      SAVED|saved) break ;;
      *) echo -e "  ${DIM}Back it up with the command above, then type SAVED to continue.${NC}" ;;
    esac
  done
fi

# ══════════════════════════════════════════════════════════════
# SCREEN 4: Fund your node
#
# Gateway mode never spends from the node wallet on its own: it has
# no adverts to pay for (no public_url, and with named_peers set the
# advertiser is never built) and tip updates use the free path. So a
# gateway skips this screen entirely — one line instead.
# ══════════════════════════════════════════════════════════════

if [ "$NODE_MODE" = "gateway" ]; then
  echo -e "  ${DIM}Gateway mode never spends from this node's wallet — no funding needed.${NC}"
  echo -e "  ${DIM}Find its address later with: sudo anvil info -config ${CONFIG_FILE}${NC}"
else
  clear_screen
  echo ""
  echo ""
  echo -e "  ${BOLD}━━━ STEP 3 of 4: Fund Your Node ━━━${NC}"
  echo ""
  echo ""
  echo -e "  Your node needs BSV to operate. Send ${BOLD}1,000,000 satoshis${NC}"
  echo -e "  (about \$0.50 USD) to this address:"
  echo ""
  echo ""

  if [ -n "$WALLET_ADDR" ]; then
    echo -e "       ┌──────────────────────────────────────────┐"
    echo -e "       │                                          │"
    echo -e "       │   ${GREEN}${BOLD}${WALLET_ADDR}${NC}   │"
    echo -e "       │                                          │"
    echo -e "       └──────────────────────────────────────────┘"

    # Try to generate a QR code if qrencode is available
    if command -v qrencode &>/dev/null; then
      echo ""
      echo -e "  ${DIM}Scan with your wallet:${NC}"
      echo ""
      qrencode -t ANSIUTF8 -m 2 "bitcoin:${WALLET_ADDR}?sv&amount=0.01" 2>/dev/null | while IFS= read -r line; do
        echo "       $line"
      done
    else
      # Try to install qrencode silently
      apt-get install -y qrencode >/dev/null 2>&1 || true
      if command -v qrencode &>/dev/null; then
        echo ""
        echo -e "  ${DIM}Scan with your wallet:${NC}"
        echo ""
        qrencode -t ANSIUTF8 -m 2 "bitcoin:${WALLET_ADDR}?sv&amount=0.01" 2>/dev/null | while IFS= read -r line; do
          echo "       $line"
        done
      fi
    fi
  else
    echo -e "  ${RED}Could not derive address. Run manually:${NC}"
    echo -e "    ${CYAN}anvil info -config ${CONFIG_FILE}${NC}"
  fi

  echo ""
  echo ""
  echo -e "  ${YELLOW}${BOLD}After sending, wait for 1 confirmation.${NC}"
  echo ""
  echo -e "  ${DIM}While you wait, your node is syncing block headers${NC}"
  echo -e "  ${DIM}in the background. We'll show you the progress next.${NC}"
  echo ""

  pause_msg
fi

# ══════════════════════════════════════════════════════════════
# SCREEN 5: Header sync progress
# ══════════════════════════════════════════════════════════════

clear_screen
echo ""
echo ""
echo -e "  ${BOLD}━━━ STEP 4 of 4: Syncing Block Headers ━━━${NC}"
echo ""
echo ""
echo -e "  ${DIM}Your node is downloading BSV block headers (80 bytes each).${NC}"
echo -e "  ${DIM}This is NOT the full blockchain — just headers for SPV${NC}"
echo -e "  ${DIM}verification. Usually takes 1-3 minutes.${NC}"
echo ""
echo ""

LAST_HEIGHT=0
PREV_HEIGHT=0
STALL_COUNT=0
SYNCED=false
MAX_WAIT="${ANVIL_INSTALL_MAX_WAIT:-300}"  # test-only override; real installs always get 300
WAITED=0

while [ "$WAITED" -lt "$MAX_WAIT" ]; do
  STATUS=$(curl -s "http://127.0.0.1:${API_PORT}/status" 2>/dev/null || echo "")

  if [ -n "$STATUS" ]; then
    HEIGHT=$(echo "$STATUS" | python3 -c "import sys,json; print(json.load(sys.stdin).get('headers',{}).get('height',0))" 2>/dev/null || echo "0")

    if [ "$HEIGHT" -gt 0 ]; then
      if [ "$HEIGHT" = "$PREV_HEIGHT" ] && [ "$HEIGHT" -gt 900000 ]; then
        STALL_COUNT=$((STALL_COUNT + 1))
        if [ "$STALL_COUNT" -ge 3 ]; then
          SYNCED=true
          LAST_HEIGHT=$HEIGHT
          break
        fi
      else
        STALL_COUNT=0
      fi
      PREV_HEIGHT=$HEIGHT
      LAST_HEIGHT=$HEIGHT

      APPROX_TIP=942000
      [ "$HEIGHT" -gt "$APPROX_TIP" ] && APPROX_TIP=$HEIGHT
      PCT=$((HEIGHT * 100 / APPROX_TIP))
      BAR_WIDTH=40
      FILLED=$((PCT * BAR_WIDTH / 100))
      EMPTY=$((BAR_WIDTH - FILLED))
      BAR=""
      SPACE=""
      for ((i=0; i<FILLED; i++)); do BAR="${BAR}█"; done
      for ((i=0; i<EMPTY; i++)); do SPACE="${SPACE}░"; done

      printf "\r    ${CYAN}${BAR}${SPACE}${NC}  ${BOLD}%3d%%${NC}  block %s  " "$PCT" "$HEIGHT"
    fi
  else
    printf "\r    ${DIM}⏳  Starting up...${NC}                                        "
  fi

  sleep 2
  WAITED=$((WAITED + 2))
done

echo ""

if [ "$SYNCED" = true ]; then
  echo ""
  echo -e "    ${GREEN}✓${NC} Synced to block ${BOLD}${LAST_HEIGHT}${NC} — your node is at the chain tip."
else
  echo ""
  echo -e "    ${YELLOW}⏳${NC} Still syncing (block ${LAST_HEIGHT}). Running in background."
  echo -e "    ${DIM}   Check: curl -s http://localhost:${API_PORT}/status${NC}"
fi

sleep 2

# ══════════════════════════════════════════════════════════════
# SCREEN 6: Final — claim funds + you're live
# ══════════════════════════════════════════════════════════════

clear_screen
echo ""
echo ""
cat << 'DONE_ART'

       ╔═══════════════════════════════════════════════════════╗
       ║                                                       ║
       ║              ◆  YOUR NODE IS LIVE  ◆                  ║
       ║                                                       ║
       ╚═══════════════════════════════════════════════════════╝

DONE_ART

echo ""
echo -e "  Headers are synced. Your node is connected to the Anvil"
echo -e "  mesh and peering with other nodes automatically."
echo ""
echo ""

if [ -n "$WALLET_ADDR" ]; then
  echo -e "  ${BOLD}LAST STEP: Claim your funds${NC}"
  echo ""
  echo -e "  ${DIM}If you've already sent BSV to your address and it has${NC}"
  echo -e "  ${DIM}at least 1 confirmation, run this command to import${NC}"
  echo -e "  ${DIM}the funds into your node's wallet:${NC}"
  echo ""
  echo -e "    ${CYAN}curl -X POST http://localhost:${API_PORT}/wallet/scan \\${NC}"
  echo -e "    ${CYAN}  -H \"Authorization: Bearer \$(sudo anvil token -config ${CONFIG_FILE})\"${NC}"
  echo ""
  echo -e "  ${DIM}Run this any time you send more funds to your node.${NC}"
  echo ""
  echo ""
fi

echo -e "  ${DIM}─────────────────────────────────────────────────────────${NC}"
echo ""
echo -e "  ${BOLD}YOUR NODE${NC}"
echo ""
if [ -n "$WALLET_ADDR" ]; then
  echo -e "    Address:     ${GREEN}${WALLET_ADDR}${NC}"
fi
if [ -n "$IDENTITY" ]; then
  echo -e "    Identity:    ${DIM}${IDENTITY}${NC}"
fi
echo -e "    API:         ${CYAN}http://localhost:${API_PORT}/status${NC}"
echo -e "    Config:      /etc/anvil/node-a.toml"
echo -e "    Private key: /etc/anvil/node-a.env"
echo ""

if [ "$NODE_MODE" = "gateway" ]; then
  echo -e "  ${DIM}─────────────────────────────────────────────────────────${NC}"
  echo ""
  echo -e "  ${BOLD}PAIR WITH ANOTHER GATEWAY${NC}"
  echo ""
  echo -e "  ${DIM}This node peers only with the gateways you name — no public${NC}"
  echo -e "  ${DIM}mesh, no public listing. Get the exact command to hand to${NC}"
  echo -e "  ${DIM}your other gateway's operator:${NC}"
  echo ""
  echo -e "    ${CYAN}sudo anvil gateway info${NC}"
  echo ""
  echo -e "  ${DIM}Allow a site once you know its domain or on-chain origin:${NC}"
  echo ""
  echo -e "    ${CYAN}sudo anvil gateway site add <domain-or-origin>${NC}"
  echo ""
fi

echo -e "  ${DIM}─────────────────────────────────────────────────────────${NC}"
echo ""
echo -e "  ${BOLD}USEFUL COMMANDS${NC}"
echo ""
echo -e "    ${YELLOW}${BOLD}anvil help${NC}                                 ${YELLOW}All commands${NC}"
echo -e "    ${CYAN}sudo anvil info${NC}                            Node info"
echo -e "    ${CYAN}sudo anvil doctor${NC}                          Diagnostics"
echo -e "    ${CYAN}sudo journalctl -u anvil-a -f${NC}              Live logs"
echo -e "    ${CYAN}sudo systemctl restart anvil-a${NC}             Restart"
echo ""
echo -e "  ${DIM}─────────────────────────────────────────────────────────${NC}"
echo ""
echo -e "  ${BOLD}RENAME YOUR NODE${NC}"
echo ""
echo -e "  ${DIM}Your node was auto-named from its identity key.${NC}"
echo -e "  ${DIM}To give it a custom name:${NC}"
echo ""
echo -e "    ${CYAN}sudo sed -i 's|name = \"anvil-.*\"|name = \"my-node-name\"|' ${CONFIG_FILE}${NC}"
echo -e "    ${CYAN}sudo systemctl restart anvil-a${NC}"
echo ""
echo -e "  ${DIM}─────────────────────────────────────────────────────────${NC}"
echo ""
echo -e "  ${RED}${BOLD}  OPEN YOUR FIREWALL${NC}"
echo ""
if [ "$NODE_MODE" = "gateway" ]; then
  echo -e "  ${RED}  Ports 8333 (mesh) and 9333 (API) should be open only to your${NC}"
  echo -e "  ${RED}  peer gateways' addresses — this is a closed network, not a${NC}"
  echo -e "  ${RED}  public mesh node.${NC}"
  echo ""
  echo -e "  ${RED}  Ports 80 and 443 are bound now and must be open to the internet:${NC}"
  echo -e "  ${RED}  80 for ACME certificate issuance, 443 for site traffic.${NC}"
  echo ""
else
  echo -e "  ${RED}  Ports 8333 (mesh) and 9333 (API) MUST be open for${NC}"
  echo -e "  ${RED}  inbound connections or your node cannot join the mesh.${NC}"
  echo ""
  echo -e "    ${CYAN}sudo ufw allow 8333/tcp${NC}"
  echo -e "    ${CYAN}sudo ufw allow 9333/tcp${NC}"
  echo ""
fi
echo -e "  ${DIM}─────────────────────────────────────────────────────────${NC}"
echo ""
echo -e "  ${BOLD}YOUR EXPLORER${NC}"
echo ""
echo -e "  ${DIM}Visit your node's explorer in a browser:${NC}"
echo ""
echo -e "    ${CYAN}http://$(curl -4 -s ifconfig.me 2>/dev/null || echo '<your-ip>'):${API_PORT}/explorer${NC}"
echo ""
echo -e "  ${DIM}To log in and manage your wallet from the Explorer:${NC}"
echo ""
echo -e "    ${CYAN}sudo anvil token${NC}    ${DIM}→ copy the token → paste in Explorer → Node Login${NC}"
echo ""
echo ""
echo -e "  ${GREEN}${BOLD}Welcome to the Anvil mesh. ◆${NC}"
echo ""
echo ""
