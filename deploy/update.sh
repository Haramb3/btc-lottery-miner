#!/usr/bin/env bash
# Update the miner inside an existing LXC. Run as root on the Proxmox node:
#   bash deploy/update.sh <CTID> <full-commit-sha>
set -euo pipefail

CTID="${1:-}"
SHA="${2:-}"
[[ "$CTID" =~ ^[0-9]+$ && "$SHA" =~ ^[0-9a-f]{40}$ ]] || { echo "Usage: $0 <CTID> <full-commit-sha>" >&2; exit 1; }

pct exec "$CTID" -- bash -s -- "$SHA" <<'IN_LXC'
set -euo pipefail
SHA="$1"
APP=/opt/btc-lottery-miner
GO_VERSION=1.26.12
case "$(uname -m)" in
  x86_64)  ARCH=amd64; SUM=625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f ;;
  aarch64) ARCH=arm64; SUM=f9d17b1a3568a74cf5ff519f43de64dd6b90460fb0fc875324b3df8aba991428 ;;
  *) echo "Unsupported architecture" >&2; exit 1 ;;
esac

work="$(mktemp -d /var/tmp/miner-update.XXXXXX)"
trap 'rm -rf "$work"' EXIT
cd "$work"
curl -fsSL "https://go.dev/dl/go$GO_VERSION.linux-$ARCH.tar.gz" -o go.tgz
echo "$SUM  go.tgz" | sha256sum -c -
tar -xzf go.tgz
mkdir src
curl -fsSL "https://github.com/Haramb3/btc-lottery-miner/archive/$SHA.tar.gz" | tar -xz -C src --strip-components=1
(cd src && HOME="$work" GOTOOLCHAIN=local CGO_ENABLED=0 "$work/go/bin/go" build -trimpath -ldflags='-s -w' -o "$work/miner" ./cmd/miner)

cp -p "$APP/btc-lottery-miner" "$APP/btc-lottery-miner.old"
install -o btcminer -g btcminer -m 755 "$work/miner" "$APP/btc-lottery-miner"
systemctl restart btc-lottery-miner
sleep 15
if [[ "$(systemctl show -p NRestarts --value btc-lottery-miner)" != 0 ]] || ! systemctl is-active --quiet btc-lottery-miner; then
  echo "New version failed to start; rolling back." >&2
  install -o btcminer -g btcminer -m 755 "$APP/btc-lottery-miner.old" "$APP/btc-lottery-miner"
  systemctl restart btc-lottery-miner
  exit 1
fi
echo "Updated to $SHA"
IN_LXC
