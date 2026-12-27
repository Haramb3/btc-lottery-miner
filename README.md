# BTC Idle Solo Lottery Miner (with Telegram Bot)

A lightweight, **zero-dependency** Go solo Bitcoin lottery miner designed to run quietly forever in the background, connecting to a solo Stratum v1 pool (like `solo.ckpool.org:3333` or `public-pool.io:21496`) and reporting stats, personal-best attempted blocks, shares, and any winning block to a Telegram bot.

> **Reality check:** Mining Bitcoin on a CPU has astronomically low odds of finding a block (hashes/sec vs. the global network's ZH/s — likely trillions of years on average). Treat this as a fun "digital lottery ticket" and learning project, not a profit strategy.
>
> **Why not send every hash to Telegram?** A CPU tests millions of candidate block hashes per second, while Telegram caps bot messages to ~1 message/second per chat. Instead, this miner sends:
> - **Per-block summaries** (whenever the network advances to a new block, ~every 10 minutes) showing block height, winning block hash (with a `mempool.space` link), `nBits`/network difficulty, job template count, **exact hashes tried on that block**, average hashrate, and your best attempted hash on that block.
> - **Periodic digests** (default every `1h`) with hashrate, total hashes, current block progress, and your latest real attempted block hash.
> - **New personal-best share alerts** whenever you beat your closest hash difficulty (rate-limited by cooldown & `MIN_NOTIFY_DIFF`).
> - **Accepted / rejected share alerts** if you hit the pool's share target.
> - **Immediate high-priority alert** (retries until delivered) if a valid Bitcoin block is found!

## Features

- **Zero external dependencies** — pure Go standard library, compiles to a single static binary.
- **Full Stratum v1 client** — `mining.subscribe`, `mining.authorize`, `mining.set_difficulty`, `mining.notify`, `mining.submit`, BIP34 block height decoding, and exponential-backoff auto-reconnect.
- **Per-block hash accounting** — tracks exact SHA-256d hashes, job refreshes, duration, and best attempt per Bitcoin block (`prevHash`) and saves the last 20 completed blocks.
- **True idle mode** — configurable worker threads (`MINER_THREADS`) and live CPU duty cycle throttling (`MINER_DUTY_CYCLE`, changeable on the fly via `/duty`), plus a `systemd` unit using `Nice=19` and `CPUSchedulingPolicy=idle`.
- **Zero-allocation hot loop** — top-64-bit target pre-filtering so almost every nonce avoids `big.Int` math.
- **Persistent state** — atomically saves lifetime hashes, uptime, all-time best difficulty/hash, shares, recent best attempts, and completed block history to `miner_state.json`.
- **Authorized Telegram Bot** — ignores commands from anyone other than `TELEGRAM_CHAT_ID`. Built-in rate limiting and `retry_after` handling.
- **Offline Simulation mode** — test everything safely with `OFFLINE_MODE=true` before pointing at a real pool.

## Telegram Commands

| Command | Description |
| :--- | :--- |
| `/status` | Live hashrate, pool status, current block & exact hashes tried on it |
| `/blocks` | Current in-progress block + last 5 completed blocks with hashes per block |
| `/best` | All-time best & session best attempted block + odds vs network target |
| `/recent` | Top 5 recent best attempted block hashes |
| `/odds` | Chance per day and year at the current hashrate |
| `/pause` | Pause mining workers (keeps bot & pool alive) |
| `/resume` | Resume mining |
| `/duty <1-100>` | Change CPU duty cycle on the fly (e.g. `/duty 20`) |
| `/interval <dur>` | Change periodic digest interval (e.g. `/interval 15m`, `/interval 1h`) |
| `/help` | List commands |

## Quick Start

### 1. Create a Telegram Bot & Get Your Chat ID
1. Message **@BotFather** on Telegram, run `/newbot`, and save your `TELEGRAM_BOT_TOKEN`.
2. Send any message to your new bot in Telegram.
3. Open `https://api.telegram.org/bot<YOUR_TOKEN>/getUpdates` in your browser and copy `message.chat.id` as `TELEGRAM_CHAT_ID`. (Or use **@userinfobot**.)

### 2. Configure `.env`
```bash
cp .env.example .env
# Edit .env with your BTC_ADDRESS, TELEGRAM_BOT_TOKEN, and TELEGRAM_CHAT_ID
```

### 3. Build & Run
```bash
go build -o btc-lottery-miner ./cmd/miner
./btc-lottery-miner -env .env
```

To test right away without a Bitcoin address or pool connection:
```bash
OFFLINE_MODE=true MINER_THREADS=1 MINER_DUTY_CYCLE=20 ./btc-lottery-miner
```

## Run Forever

### Option A: `systemd` (Linux, recommended for idle background mining)
```bash
sudo mkdir -p /opt/btc-lottery-miner
sudo cp btc-lottery-miner .env /opt/btc-lottery-miner/
sudo cp btc-lottery-miner.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now btc-lottery-miner
sudo journalctl -u btc-lottery-miner -f
```

### Option B: Docker Compose (recommended for an HP Mini PC at home)
The included `docker-compose.yml` is tuned for 24/7 quiet home-server operation:
- **Always restarts** (`restart: unless-stopped`) across crashes and power-loss reboots.
- **Low priority & quiet thermals** (`cpus: "1.0"`, `cpu_shares: 128`, `mem_limit: "64m"`), plus `MINER_DUTY_CYCLE=25` by default so your Mini PC fan stays quiet and other containers keep full responsiveness.
- **Minimal SSD wear & log rotation** (`read_only: true`, logs capped at 3 × 10 MB, only `./data/miner_state.json` persisted).
- **Hardened non-root container** (`cap_drop: ALL`, `no-new-privileges`).

```bash
cp .env.example .env
mkdir -p data
# Edit .env with your BTC_ADDRESS, TELEGRAM_BOT_TOKEN, and TELEGRAM_CHAT_ID
# (Optional) lower MINER_DUTY_CYCLE=15 if you want even lower temps/power draw
docker compose up -d --build
docker compose logs -f
```
> If your Linux user ID isn't `1000`, run with `PUID=$(id -u) PGID=$(id -g) docker compose up -d --build` (or add `PUID`/`PGID` to `.env`) so `./data/miner_state.json` is writable.

Useful maintenance commands:
```bash
docker compose restart        # Reload after changing .env
docker compose down           # Graceful stop (saves state + notifies Telegram)
cat data/miner_state.json     # Inspect lifetime stats & best attempt
```

(Or, for a quick test without Compose:)
```bash
docker build -t btc-lottery-miner .
docker run -d --name btc-miner --restart unless-stopped \
  --cpus="1.0" --cpu-shares=128 --memory="64m" --read-only \
  --env-file .env -v "$(pwd)/data:/data" \
  btc-lottery-miner
```

### Option C: Proxmox VE LXC (recommended if your HP Mini PC runs Proxmox)
The included [`deploy/proxmox-lxc.sh`](deploy/proxmox-lxc.sh) script runs from your **Proxmox node console** (as `root`) and automates everything:
- Auto-detects the next free `CTID`, active `rootdir` & `vztmpl` storage, and bridge (`vmbr0`).
- Downloads the Debian 12 LXC template if not cached yet.
- If you don't have a Bitcoin payout address yet, it automatically offers to run [`deploy/create-wallet.sh`](deploy/create-wallet.sh) right on the **Proxmox host** (never inside the LXC) to generate a fresh, encrypted single-use `bc1q...` (P2WPKH) payout wallet — only the public address is passed into the mining LXC.
- Creates a lightweight **unprivileged LXC** (`1 vCPU`, `cpuunits=128`, `256 MB RAM`, `2 GB disk`, `onboot=1`).
- Securely prompts for `TELEGRAM_BOT_TOKEN` (hidden input) — **never paste tokens in chat** — and can even auto-detect your `TELEGRAM_CHAT_ID` after you message `/start` to your bot.
- Installs either the prebuilt matching-arch binary or compiles a fresh static Go `1.24` binary inside the LXC and deletes Go afterwards so the container stays tiny.
- Configures a hardened `btcminer` user, idle `systemd` service (`Nice=19`, `CPUSchedulingPolicy=idle`, `Restart=always`), and a `20 MB` `journald` log cap so logs never fill your disk.

Deploy from your **Proxmox node console**. Pick a commit you have reviewed, and read the script before running it as root:
```bash
SHA=<reviewed-commit-sha>
curl -fsSL "https://github.com/Haramb3/btc-lottery-miner/archive/$SHA.tar.gz" | tar -xz -C /root
less "/root/btc-lottery-miner-$SHA/deploy/proxmox-lxc.sh"
bash "/root/btc-lottery-miner-$SHA/deploy/proxmox-lxc.sh"
```
*(You can also pass overrides non-interactively, e.g. `CTID=120 MINER_DUTY_CYCLE=15 OFFLINE_MODE=true bash deploy/proxmox-lxc.sh`.)*

### Wallet & Post-Quantum Note (`deploy/create-wallet.sh`)
> Prefer a hardware or offline wallet. This script handles the private key and passphrase on the host, including temporary files on disk,. The installer runs it if you leave the payout address blank.
- As of December 2026, Bitcoin mainnet does **not** yet have active post-quantum signature schemes (BIP-360 / P2MR `bc1z...` and Waystone/SHRINCS are still proposals).
- The most quantum-resistant spendable Bitcoin address today is a **fresh, never-reused native SegWit (`bc1q...`, P2WPKH)** address, because your public key stays hidden behind `HASH160` (`RIPEMD160(SHA256(pubkey))`) until you spend from it (unlike Taproot `bc1p...`, which exposes the public key immediately).
- [`deploy/create-wallet.sh`](deploy/create-wallet.sh) uses OpenSSL's audited `secp256k1` CSPRNG, verifies all encoding math against the official Bitcoin test vector (`privkey=1` → `bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4`), and stores the private key/WIF encrypted with `AES-256-CBC` + `PBKDF2-SHA512` (600,000 iterations) in `/root/.btc-lottery-wallet/wallet.json.enc` (`chmod 400`).
- Back up `/root/.btc-lottery-wallet/wallet.json.enc` (and remember your passphrase) **off** the Mini PC. Verify decryption anytime with `bash deploy/create-wallet.sh --decrypt`.

After deployment (replace `120` with your printed CTID):
```bash
pct exec 120 -- journalctl -u btc-lottery-miner -f
pct exec 120 -- cat /opt/btc-lottery-miner/miner_state.json
pct exec 120 -- nano /opt/btc-lottery-miner/.env && pct exec 120 -- systemctl restart btc-lottery-miner
```

## Updating a Proxmox install
From the Proxmox node console, with a commit you have reviewed:
```bash
bash deploy/update.sh <CTID> <commit-sha>
```
Wallet, settings and stats are kept. `/duty` and `/interval` values are saved and override `.env`.

## Running Tests & Benchmarks
```bash
go test -race -v ./...
go test -bench=. ./internal/miner
```

## Project Layout
- `cmd/miner/main.go` — orchestration, Telegram commands, periodic digests, graceful shutdown
- `internal/btc/header.go` — Bitcoin header serialization, Merkle root, Stratum byte ordering, target/difficulty math, BIP34 height decoding
- `internal/stratum/client.go` — Stratum v1 TCP client with auto-reconnect
- `internal/miner/engine.go` — multi-worker idle SHA-256d engine with duty-cycle throttling
- `internal/state/store.go` — atomic JSON persistence
- `internal/telegram/bot.go` — rate-limited Telegram Bot API client & command poller
- `internal/config/config.go` — `.env` and environment variable loader
