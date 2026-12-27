#!/usr/bin/env bash
# =============================================================================
# BTC Idle Solo Lottery Miner — Proxmox VE LXC Deployment Script
#
# Run as root from your Proxmox node console (HP Mini PC):
#   bash deploy/proxmox-lxc.sh
#
# Secrets (such as TELEGRAM_BOT_TOKEN) are prompted securely (hidden input) and
# pushed directly into the LXC at /opt/btc-lottery-miner/.env (chmod 600).
# They are never echoed, logged, or stored permanently on the Proxmox host.
#
# Optional env var overrides (for scripted/non-interactive runs):
#   CTID, HOSTNAME, CORES, MEMORY, SWAP, DISK_GB, STORAGE, TEMPLATE_STORAGE,
#   BRIDGE, IP_CONFIG, CPU_UNITS, CPU_LIMIT, UNPRIVILEGED, ONBOOT,
#   STRATUM_HOST, STRATUM_PORT, BTC_ADDRESS, WORKER_NAME, OFFLINE_MODE,
#   MINER_THREADS, MINER_DUTY_CYCLE, TELEGRAM_BOT_TOKEN, TELEGRAM_CHAT_ID,
#   REPORT_INTERVAL, BEST_NOTIFY_COOLDOWN, MIN_NOTIFY_DIFF,
#   NOTIFY_BLOCK_SUMMARY, NOTIFY_POOL_EVENTS, NOTIFY_NEW_JOBS,
#   BIN_PATH, GIT_REPO, GO_VERSION
# =============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(cd -- "$SCRIPT_DIR/.." && pwd)"

GO_VERSION="${GO_VERSION:-1.26.12}"
# Official SHA-256 sums from https://go.dev/dl/ (set GO_SHA256 if you override GO_VERSION).
GO_SHA256="${GO_SHA256:-}"
APP_DIR="/opt/btc-lottery-miner"
SERVICE_NAME="btc-lottery-miner"
TMP_FILES=()

cleanup() {
  for f in "${TMP_FILES[@]:-}"; do
    if [[ -n "$f" && -e "$f" ]]; then
      rm -rf -- "$f"
    fi
  done
}
trap cleanup EXIT

info()  { printf '\033[1;34m[info]\033[0m %s\n' "$*"; }
ok()    { printf '\033[1;32m[ok]\033[0m   %s\n' "$*"; }
warn()  { printf '\033[1;33m[warn]\033[0m %s\n' "$*"; }
die()   { printf '\033[1;31m[err]\033[0m  %s\n' "$*" >&2; exit 1; }

require_proxmox() {
  [[ $EUID -eq 0 ]] || die "Please run this script as root on your Proxmox node console."
  command -v pct >/dev/null 2>&1 || die "'pct' not found. Run this script on a Proxmox VE host."
  command -v pvesm >/dev/null 2>&1 || die "'pvesm' not found. Run this script on a Proxmox VE host."
  command -v pveam >/dev/null 2>&1 || die "'pveam' not found. Run this script on a Proxmox VE host."
  command -v pvesh >/dev/null 2>&1 || die "'pvesh' not found. Run this script on a Proxmox VE host."
}

detect_storage() {
  local content="$1"
  pvesm status --content "$content" 2>/dev/null | awk 'NR>1 && $3=="active" {print $1; exit}'
}

detect_bridge() {
  if ip link show vmbr0 >/dev/null 2>&1; then
    echo "vmbr0"
    return
  fi
  ip -o link show | awk -F': ' '/vmbr[0-9]+/ {print $2; exit}'
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64)  echo "amd64" ;;
    aarch64|arm64) echo "arm64" ;;
    *) die "Unsupported host architecture: $(uname -m)" ;;
  esac
}

prompt_default() {
  local var_name="$1"
  local label="$2"
  local default_val="$3"
  local current="${!var_name:-}"
  if [[ -n "$current" ]]; then
    return
  fi
  local input=""
  read -r -p "$label [$default_val]: " input || true
  printf -v "$var_name" '%s' "${input:-$default_val}"
}

prompt_secret() {
  local var_name="$1"
  local label="$2"
  local current="${!var_name:-}"
  if [[ -n "$current" ]]; then
    return
  fi
  local input=""
  read -r -s -p "$label (hidden, leave blank to skip): " input || true
  echo ""
  printf -v "$var_name" '%s' "$input"
}

check_binary_arch_match() {
  local bin="$1"
  local arch="$2"
  [[ -f "$bin" ]] || return 1
  if command -v file >/dev/null 2>&1; then
    local desc
    desc="$(file -b "$bin" 2>/dev/null || true)"
    case "$arch" in
      amd64) [[ "$desc" == *"ELF 64-bit"* && "$desc" == *"x86-64"* ]] || return 1 ;;
      arm64) [[ "$desc" == *"ELF 64-bit"* && ( "$desc" == *"ARM aarch64"* || "$desc" == *"arm64"* ) ]] || return 1 ;;
    esac
    return 0
  fi
  # Without 'file', only trust an explicitly provided BIN_PATH.
  [[ -n "${BIN_PATH:-}" ]]
}

detect_chat_id_via_lxc() {
  local ctid="$1"
  local token_file="$2"
  warn "Send any message (e.g. /start) to your Telegram bot now, then press Enter to auto-detect your chat ID." >&2
  read -r -p "Press Enter when ready (or Ctrl+C to abort): " _ || true

  # Pass token via temporary file inside LXC so it never appears in process args.
  pct push "$ctid" "$token_file" /tmp/.tg_tok --perms 600
  local chat_id
  chat_id="$(pct exec "$ctid" -- bash -c '
    set -euo pipefail
    trap "rm -f /tmp/.tg_tok" EXIT
    TOK="$(cat /tmp/.tg_tok)"
    # URL goes via stdin so the token stays out of the process arguments.
    BODY="$(printf "url = \"https://api.telegram.org/bot%s/getUpdates\"\n" "$TOK" | curl -fsS --max-time 15 -K - || true)"
    printf "%s" "$BODY" | python3 -c "
import json, sys
try:
    data = json.load(sys.stdin)
    for u in reversed(data.get(\"result\", [])):
        msg = u.get(\"message\") or u.get(\"edited_message\") or {}
        cid = msg.get(\"chat\", {}).get(\"id\")
        if cid is not None:
            print(cid)
            break
except Exception:
    pass
"
  ' 2>/dev/null || true)"
  [[ "$chat_id" =~ ^-?[0-9]+$ ]] || chat_id=""
  echo "$chat_id"
}

main() {
  require_proxmox

  local HOST_ARCH
  HOST_ARCH="$(detect_arch)"
  if [[ -z "$GO_SHA256" ]]; then
    case "$GO_VERSION-$HOST_ARCH" in
      1.26.12-amd64) GO_SHA256=625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f ;;
      1.26.12-arm64) GO_SHA256=f9d17b1a3568a74cf5ff519f43de64dd6b90460fb0fc875324b3df8aba991428 ;;
      *) die "No pinned checksum for Go $GO_VERSION ($HOST_ARCH); set GO_SHA256." ;;
    esac
  fi

  echo ""
  echo "=========================================================="
  echo "  BTC Idle Solo Lottery Miner — Proxmox LXC Installer"
  echo "=========================================================="
  echo ""

  # Detect Proxmox defaults.
  local DEFAULT_CTID DEFAULT_STORAGE DEFAULT_TMPL_STORAGE DEFAULT_BRIDGE
  DEFAULT_CTID="$(pvesh get /cluster/nextid)"
  DEFAULT_STORAGE="$(detect_storage rootdir)"
  DEFAULT_TMPL_STORAGE="$(detect_storage vztmpl)"
  DEFAULT_BRIDGE="$(detect_bridge)"

  [[ -n "$DEFAULT_STORAGE" ]] || die "No active storage supporting LXC rootdir found."
  [[ -n "$DEFAULT_TMPL_STORAGE" ]] || die "No active storage supporting vztmpl templates found."
  [[ -n "$DEFAULT_BRIDGE" ]] || die "No vmbr* network bridge found."

  # Gather LXC parameters.
  prompt_default CTID             "LXC Container ID"            "$DEFAULT_CTID"
  prompt_default HOSTNAME         "LXC Hostname"                "btc-lottery-miner"
  prompt_default STORAGE          "Rootfs storage"              "$DEFAULT_STORAGE"
  prompt_default TEMPLATE_STORAGE "Template storage"            "$DEFAULT_TMPL_STORAGE"
  prompt_default BRIDGE           "Network bridge"              "$DEFAULT_BRIDGE"
  prompt_default IP_CONFIG        "IP config (dhcp or CIDR,gw)" "dhcp"
  prompt_default CORES            "vCPU cores"                  "1"
  prompt_default CPU_LIMIT        "CPU limit (cores max)"       "1"
  prompt_default CPU_UNITS        "CPU weight (lower=quieter)"  "128"
  prompt_default MEMORY           "RAM (MB)"                    "256"
  prompt_default SWAP             "Swap (MB)"                   "128"
  prompt_default DISK_GB          "Disk size (GB)"              "2"
  UNPRIVILEGED="${UNPRIVILEGED:-1}"
  ONBOOT="${ONBOOT:-1}"

  if pct status "$CTID" >/dev/null 2>&1; then
    die "Container ID $CTID already exists. Choose a different CTID."
  fi

  # Gather miner settings.
  echo ""
  info "Miner configuration (saved privately inside the LXC at $APP_DIR/.env)"
  prompt_default OFFLINE_MODE        "Offline simulation mode? (true/false)" "false"
  if [[ "$OFFLINE_MODE" != "true" ]]; then
    prompt_default STRATUM_HOST      "Stratum solo pool host"                "solo.ckpool.org"
    prompt_default STRATUM_PORT      "Stratum solo pool port"                "3333"
    if [[ -z "${BTC_ADDRESS:-}" ]]; then
      if [[ -f /root/.btc-lottery-wallet/address.txt ]]; then
        local existing_addr
        existing_addr="$(tr -d '[:space:]' < /root/.btc-lottery-wallet/address.txt)"
        if [[ -n "$existing_addr" ]]; then
          ok "Found existing Proxmox host wallet: $existing_addr"
          read -r -p "Use this address? [Y/n]: " use_existing || true
          if [[ ! "${use_existing:-Y}" =~ ^[Nn]$ ]]; then
            BTC_ADDRESS="$existing_addr"
          fi
        fi
      fi
    fi
    if [[ -z "${BTC_ADDRESS:-}" ]]; then
      read -r -p "Bitcoin payout address (leave blank to generate encrypted bc1q... wallet on host): " BTC_ADDRESS || true
    fi
    if [[ -z "${BTC_ADDRESS:-}" ]]; then
      if [[ -x "$SCRIPT_DIR/create-wallet.sh" || -f "$SCRIPT_DIR/create-wallet.sh" ]]; then
        bash "$SCRIPT_DIR/create-wallet.sh"
        BTC_ADDRESS="$(tr -d '[:space:]' < /root/.btc-lottery-wallet/address.txt)"
      else
        die "BTC_ADDRESS is required unless OFFLINE_MODE=true (or deploy/create-wallet.sh is present)."
      fi
    fi
    [[ -n "${BTC_ADDRESS:-}" ]] || die "BTC_ADDRESS is required unless OFFLINE_MODE=true."
  else
    STRATUM_HOST="${STRATUM_HOST:-solo.ckpool.org}"
    STRATUM_PORT="${STRATUM_PORT:-3333}"
    BTC_ADDRESS="${BTC_ADDRESS:-OFFLINE_SIMULATION}"
  fi
  prompt_default WORKER_NAME         "Worker name"                           "hp-minipc-lxc"
  prompt_default MINER_THREADS       "Mining threads"                        "1"
  prompt_default MINER_DUTY_CYCLE    "CPU duty cycle % (1-100, quiet=15-25)" "25"
  prompt_default REPORT_INTERVAL     "Telegram summary interval"             "24h"
  prompt_default BEST_NOTIFY_COOLDOWN "Best-share alert cooldown"            "5m"
  prompt_default MIN_NOTIFY_DIFF     "Min diff for best-share alert"         "1.0"
  prompt_default NOTIFY_BLOCK_SUMMARY "Send per-block hash summaries?"       "false"
  prompt_default NOTIFY_POOL_EVENTS  "Send pool connect/disconnect alerts?"  "true"
  prompt_default NOTIFY_NEW_JOBS     "Send every template refresh (noisy)?"  "false"

  # Gather Telegram credentials securely (hidden input).
  echo ""
  prompt_secret TELEGRAM_BOT_TOKEN "Telegram Bot Token"
  TELEGRAM_CHAT_ID="${TELEGRAM_CHAT_ID:-}"

  # Verify we have source or prebuilt binary before creating the LXC.
  local USE_PREBUILT=""
  local CANDIDATE_BIN="${BIN_PATH:-$PROJECT_DIR/btc-lottery-miner}"
  if check_binary_arch_match "$CANDIDATE_BIN" "$HOST_ARCH"; then
    USE_PREBUILT="$CANDIDATE_BIN"
    info "Will push prebuilt binary: $USE_PREBUILT ($HOST_ARCH)"
  elif [[ -f "$PROJECT_DIR/go.mod" && -f "$PROJECT_DIR/cmd/miner/main.go" ]]; then
    info "Will build Go $GO_VERSION static binary inside the LXC (and remove Go afterwards)."
  elif [[ -n "${GIT_REPO:-}" ]]; then
    info "Will clone $GIT_REPO and build inside the LXC."
  else
    die "Could not find project source ($PROJECT_DIR/go.mod), prebuilt binary, or GIT_REPO."
  fi

  # Download Debian 12 LXC template if not cached.
  info "Checking Debian 12 LXC template on '$TEMPLATE_STORAGE'..."
  local TMPL_NAME
  TMPL_NAME="$(pveam list "$TEMPLATE_STORAGE" 2>/dev/null | awk '/debian-12-standard_.*_'"$HOST_ARCH"'\.tar\.(zst|xz|gz)/ {print $1; exit}' || true)"
  if [[ -z "$TMPL_NAME" ]]; then
    info "Updating template index and downloading latest Debian 12 ($HOST_ARCH) template..."
    pveam update
    local REMOTE_TMPL
    REMOTE_TMPL="$(pveam available --section system | awk '/debian-12-standard_.*_'"$HOST_ARCH"'\.tar\.(zst|xz|gz)/ {print $2}' | sort -V | tail -n 1)"
    [[ -n "$REMOTE_TMPL" ]] || die "Could not find a Debian 12 ($HOST_ARCH) template in pveam."
    pveam download "$TEMPLATE_STORAGE" "$REMOTE_TMPL"
    TMPL_NAME="${TEMPLATE_STORAGE}:vztmpl/${REMOTE_TMPL}"
  fi
  ok "Using template: $TMPL_NAME"

  # Build network argument.
  local NET0="name=eth0,bridge=${BRIDGE},ip=${IP_CONFIG}"
  if [[ "$IP_CONFIG" != "dhcp" && "$IP_CONFIG" != *"gw="* ]]; then
    warn "IP_CONFIG has no 'gw=' specified; make sure routing is configured."
  fi

  # Create LXC container.
  info "Creating unprivileged LXC $CTID ($HOSTNAME)..."
  pct create "$CTID" "$TMPL_NAME" \
    --hostname "$HOSTNAME" \
    --cores "$CORES" \
    --cpulimit "$CPU_LIMIT" \
    --cpuunits "$CPU_UNITS" \
    --memory "$MEMORY" \
    --swap "$SWAP" \
    --rootfs "${STORAGE}:${DISK_GB}" \
    --net0 "$NET0" \
    --unprivileged "$UNPRIVILEGED" \
    --onboot "$ONBOOT" \
    --features nesting=0 \
    --start 0

  ok "LXC $CTID created."
  info "Starting LXC $CTID..."
  pct start "$CTID"

  # Wait for networking inside the LXC.
  info "Waiting for network connectivity inside LXC $CTID..."
  local net_ok=0
  for _ in $(seq 1 30); do
    if pct exec "$CTID" -- getent hosts deb.debian.org >/dev/null 2>&1; then
      net_ok=1
      break
    fi
    sleep 2
  done
  [[ "$net_ok" -eq 1 ]] || warn "Network check timed out; continuing anyway (apt may fail if DHCP/DNS isn't ready)."

  # Install minimal runtime packages.
  info "Installing ca-certificates and minimal runtime packages..."
  pct exec "$CTID" -- env DEBIAN_FRONTEND=noninteractive apt-get update -qq
  pct exec "$CTID" -- env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
    ca-certificates curl tzdata python3 >/dev/null

  # Auto-detect Telegram Chat ID if token provided and chat ID omitted.
  if [[ -n "$TELEGRAM_BOT_TOKEN" && -z "$TELEGRAM_CHAT_ID" ]]; then
    if [[ -t 0 ]]; then
      read -r -p "Telegram Chat ID (leave blank to auto-detect from bot): " TELEGRAM_CHAT_ID || true
    fi
    if [[ -z "$TELEGRAM_CHAT_ID" ]]; then
      local tok_tmp
      tok_tmp="$(mktemp)"
      TMP_FILES+=("$tok_tmp")
      chmod 600 "$tok_tmp"
      printf '%s' "$TELEGRAM_BOT_TOKEN" > "$tok_tmp"
      TELEGRAM_CHAT_ID="$(detect_chat_id_via_lxc "$CTID" "$tok_tmp")"
      rm -f "$tok_tmp"
      if [[ -n "$TELEGRAM_CHAT_ID" ]]; then
        ok "Auto-detected TELEGRAM_CHAT_ID=$TELEGRAM_CHAT_ID"
      else
        warn "Could not auto-detect chat ID. Running without Telegram until you set TELEGRAM_CHAT_ID in $APP_DIR/.env."
        TELEGRAM_BOT_TOKEN=""
      fi
    fi
  fi

  # Create dedicated unprivileged service user and app directory.
  pct exec "$CTID" -- bash -c "
    set -euo pipefail
    id -u btcminer >/dev/null 2>&1 || useradd --system --home-dir '$APP_DIR' --shell /usr/sbin/nologin btcminer
    mkdir -p '$APP_DIR'
    chown btcminer:btcminer '$APP_DIR'
    chmod 750 '$APP_DIR'
  "

  # Install binary (prebuilt fast path OR compile with official Go tarball and clean up).
  if [[ -n "$USE_PREBUILT" ]]; then
    info "Pushing prebuilt binary to LXC $CTID..."
    pct push "$CTID" "$USE_PREBUILT" "$APP_DIR/btc-lottery-miner" --perms 755
    pct exec "$CTID" -- chown btcminer:btcminer "$APP_DIR/btc-lottery-miner"
  else
    info "Building btc-lottery-miner from source inside LXC $CTID..."
    if [[ -f "$PROJECT_DIR/go.mod" ]]; then
      local src_tar
      src_tar="$(mktemp --suffix=.tar.gz)"
      TMP_FILES+=("$src_tar")
      tar -C "$PROJECT_DIR" \
        --exclude='.env' \
        --exclude='miner_state.json' \
        --exclude='miner_state.json.tmp' \
        --exclude='btc-lottery-miner' \
        --exclude='.git' \
        --exclude='data' \
        -czf "$src_tar" .
      pct push "$CTID" "$src_tar" /tmp/btc-miner-src.tar.gz
      rm -f "$src_tar"
    else
      pct exec "$CTID" -- env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends git >/dev/null
      pct exec "$CTID" -- bash -c "git clone --depth 1 '$GIT_REPO' /tmp/btc-miner-src && tar -C /tmp/btc-miner-src -czf /tmp/btc-miner-src.tar.gz . && rm -rf /tmp/btc-miner-src"
    fi

    pct exec "$CTID" -- bash -c "
      set -euo pipefail
      export PATH=\"/usr/local/go/bin:\$PATH\"
      curl -fsSL \"https://go.dev/dl/go${GO_VERSION}.linux-${HOST_ARCH}.tar.gz\" -o /tmp/go.tar.gz
      echo \"${GO_SHA256}  /tmp/go.tar.gz\" | sha256sum -c -
      rm -rf /usr/local/go
      tar -C /usr/local -xzf /tmp/go.tar.gz
      rm -f /tmp/go.tar.gz

      mkdir -p /tmp/btc-build
      tar -C /tmp/btc-build -xzf /tmp/btc-miner-src.tar.gz
      rm -f /tmp/btc-miner-src.tar.gz

      cd /tmp/btc-build
      CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o '$APP_DIR/btc-lottery-miner' ./cmd/miner
      chown btcminer:btcminer '$APP_DIR/btc-lottery-miner'
      chmod 755 '$APP_DIR/btc-lottery-miner'

      rm -rf /tmp/btc-build /usr/local/go /root/go /root/.cache/go-build
      apt-get clean
    "
  fi
  ok "Binary installed at $APP_DIR/btc-lottery-miner"

  # Stage and push .env securely (chmod 600, wiped from host immediately).
  local env_tmp
  env_tmp="$(mktemp)"
  TMP_FILES+=("$env_tmp")
  chmod 600 "$env_tmp"
  cat > "$env_tmp" <<EOF
STRATUM_HOST=${STRATUM_HOST}
STRATUM_PORT=${STRATUM_PORT}
STRATUM_PASSWORD=x
BTC_ADDRESS=${BTC_ADDRESS}
WORKER_NAME=${WORKER_NAME}
OFFLINE_MODE=${OFFLINE_MODE}

MINER_THREADS=${MINER_THREADS}
MINER_DUTY_CYCLE=${MINER_DUTY_CYCLE}

TELEGRAM_BOT_TOKEN=${TELEGRAM_BOT_TOKEN}
TELEGRAM_CHAT_ID=${TELEGRAM_CHAT_ID}

REPORT_INTERVAL=${REPORT_INTERVAL}
BEST_NOTIFY_COOLDOWN=${BEST_NOTIFY_COOLDOWN}
MIN_NOTIFY_DIFF=${MIN_NOTIFY_DIFF}
NOTIFY_BLOCK_SUMMARY=${NOTIFY_BLOCK_SUMMARY}
NOTIFY_POOL_EVENTS=${NOTIFY_POOL_EVENTS}
NOTIFY_NEW_JOBS=${NOTIFY_NEW_JOBS}

STATE_FILE=${APP_DIR}/miner_state.json
EOF

  pct push "$CTID" "$env_tmp" "$APP_DIR/.env" --perms 600
  rm -f "$env_tmp"
  pct exec "$CTID" -- chown btcminer:btcminer "$APP_DIR/.env"

  # Install hardened idle systemd service + small journald cap inside LXC.
  pct exec "$CTID" -- bash -c "
    set -euo pipefail
    cat > /etc/systemd/system/${SERVICE_NAME}.service <<'UNIT'
[Unit]
Description=BTC Idle Solo Lottery Miner with Telegram Bot
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=btcminer
Group=btcminer
WorkingDirectory=${APP_DIR}
ExecStart=${APP_DIR}/btc-lottery-miner -env ${APP_DIR}/.env
Restart=always
RestartSec=10

# Idle background priority so the HP Mini PC stays quiet and snappy.
Nice=19
CPUSchedulingPolicy=idle
IOSchedulingClass=idle

NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=${APP_DIR}

[Install]
WantedBy=multi-user.target
UNIT

    mkdir -p /etc/systemd/journald.conf.d
    cat > /etc/systemd/journald.conf.d/size-limit.conf <<'JCONF'
[Journal]
SystemMaxUse=20M
RuntimeMaxUse=10M
JCONF
    systemctl restart systemd-journald || true

    systemctl daemon-reload
    systemctl enable --now ${SERVICE_NAME}
  "

  # Brief verification.
  sleep 2
  local svc_state lxc_ip
  svc_state="$(pct exec "$CTID" -- systemctl is-active "$SERVICE_NAME" 2>/dev/null || echo "unknown")"
  lxc_ip="$(pct exec "$CTID" -- hostname -I 2>/dev/null | awk '{print $1}' || echo "unknown")"

  echo ""
  echo "=========================================================="
  ok "Deployment complete!"
  echo "=========================================================="
  echo "  LXC ID:        $CTID ($HOSTNAME)"
  echo "  LXC IP:        $lxc_ip"
  echo "  Service:       $SERVICE_NAME ($svc_state)"
  echo "  Config:        $APP_DIR/.env (chmod 600, user btcminer)"
  echo "  State file:    $APP_DIR/miner_state.json"
  echo "  Start on boot: yes (cpuunits=$CPU_UNITS, cpulimit=$CPU_LIMIT)"
  echo ""
  echo "Useful commands from your Proxmox node console:"
  echo "  pct exec $CTID -- journalctl -u $SERVICE_NAME -f"
  echo "  pct exec $CTID -- systemctl status $SERVICE_NAME"
  echo "  pct exec $CTID -- cat $APP_DIR/miner_state.json"
  echo "  pct exec $CTID -- nano $APP_DIR/.env && pct exec $CTID -- systemctl restart $SERVICE_NAME"
  echo "  pct enter $CTID"
  echo ""
}

main "$@"
