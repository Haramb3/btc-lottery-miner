#!/usr/bin/env bash
# =============================================================================
# Bitcoin Single-Use Native SegWit (bc1q...) Wallet Generator for Proxmox Host
#
# Creates a fresh P2WPKH (SegWit v0) Bitcoin payout address using OpenSSL's
# audited secp256k1 implementation + CSPRNG, verifies all encoding math against
# the official Bitcoin test vector (privkey=1 -> bc1qw508...), and saves the
# private key + WIF ENCRYPTED with AES-256 (PBKDF2-SHA512, 600k iterations)
# ONLY on the Proxmox host at /root/.btc-lottery-wallet/.
#
# Post-quantum honesty note (Dec 2026):
#   Bitcoin mainnet does NOT yet have active post-quantum signatures
#   (BIP-360 / P2MR bc1z... and Waystone/SHRINCS are still proposals).
#   A fresh, NEVER-REUSED native SegWit (bc1q..., P2WPKH) address is the most
#   quantum-resistant spendable option today because your public key remains
#   hidden behind HASH160 (RIPEMD160(SHA256(pubkey))) until you spend from it.
#   AES-256 encryption at rest provides strong post-quantum symmetric security.
#
# Usage:
#   bash deploy/create-wallet.sh              # Create encrypted wallet
#   bash deploy/create-wallet.sh --decrypt    # Decrypt & view saved wallet
#   bash deploy/create-wallet.sh --address    # Print public bc1q... address
#   bash deploy/create-wallet.sh --self-test  # Verify crypto & encoding vectors
# =============================================================================
set -euo pipefail

WALLET_DIR="${WALLET_DIR:-/root/.btc-lottery-wallet}"
ENC_FILE="$WALLET_DIR/wallet.json.enc"
ADDR_FILE="$WALLET_DIR/address.txt"
README_FILE="$WALLET_DIR/README.txt"
PBKDF2_ITERS=600000

TMP_FILES=()
cleanup() {
  for f in "${TMP_FILES[@]:-}"; do
    if [[ -n "$f" && -e "$f" ]]; then
      rm -f -- "$f"
    fi
  done
}
trap cleanup EXIT

info() { printf '\033[1;34m[info]\033[0m %s\n' "$*"; }
ok()   { printf '\033[1;32m[ok]\033[0m   %s\n' "$*"; }
warn() { printf '\033[1;33m[warn]\033[0m %s\n' "$*"; }
die()  { printf '\033[1;31m[err]\033[0m  %s\n' "$*" >&2; exit 1; }

require_tools() {
  command -v openssl >/dev/null 2>&1 || die "'openssl' is required."
  command -v python3 >/dev/null 2>&1 || die "'python3' is required."
}

# Pure-Python RIPEMD-160 (fallback when OpenSSL 3 disables legacy provider) +
# BIP-173 Bech32 + Base58Check WIF encoder with built-in official test vector.
run_encoder_py() {
  python3 - "$@" <<'PY'
import hashlib, json, struct, sys
from datetime import datetime, timezone

# --- Pure-Python RIPEMD-160 (RFC 2286 / Bosselaers spec) ---
def _rotl(x, n):
    x &= 0xFFFFFFFF
    return ((x << n) | (x >> (32 - n))) & 0xFFFFFFFF

_RL = [
    0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,
    7,4,13,1,10,6,15,3,12,0,9,5,2,14,11,8,
    3,10,14,4,9,15,8,1,2,7,0,6,13,11,5,12,
    1,9,11,10,0,8,12,4,13,3,7,15,14,5,6,2,
    4,0,5,9,7,12,2,10,14,1,3,8,11,6,15,13,
]
_RR = [
    5,14,7,0,9,2,11,4,13,6,15,8,1,10,3,12,
    6,11,3,7,0,13,5,10,14,15,8,12,4,9,1,2,
    15,5,1,3,7,14,6,9,11,8,12,2,10,0,4,13,
    8,6,4,1,3,11,15,0,5,12,2,13,9,7,10,14,
    12,15,10,4,1,5,8,7,6,2,13,14,0,3,9,11,
]
_SL = [
    11,14,15,12,5,8,7,9,11,13,14,15,6,7,9,8,
    7,6,8,13,11,9,7,15,7,12,15,9,11,7,13,12,
    11,13,6,7,14,9,13,15,14,8,13,6,5,12,7,5,
    11,12,14,15,14,15,9,8,9,14,5,6,8,6,5,12,
    9,15,5,11,6,8,13,12,5,12,13,14,11,8,5,6,
]
_SR = [
    8,9,9,11,13,15,15,5,7,7,8,11,14,14,12,6,
    9,13,15,7,12,8,9,11,7,7,12,7,6,15,13,11,
    9,7,15,11,8,6,6,14,12,13,5,14,13,13,7,5,
    15,5,8,11,14,14,6,14,6,9,12,9,12,5,15,8,
    8,5,12,9,12,5,14,6,8,13,6,5,15,13,11,11,
]
_KL = [0x00000000, 0x5A827999, 0x6ED9EBA1, 0x8F1BBCDC, 0xA953FD4E]
_KR = [0x50A28BE6, 0x5C4DD124, 0x6D703EF3, 0x7A6D76E9, 0x00000000]

def _f(j, x, y, z):
    if j < 16: return x ^ y ^ z
    if j < 32: return (x & y) | (~x & z)
    if j < 48: return (x | (~y & 0xFFFFFFFF)) ^ z
    if j < 64: return (x & z) | (y & ~z)
    return x ^ (y | (~z & 0xFFFFFFFF))

def ripemd160(data: bytes) -> bytes:
    h0, h1, h2, h3, h4 = 0x67452301, 0xEFCDAB89, 0x98BADCFE, 0x10325476, 0xC3D2E1F0
    bit_len = len(data) * 8
    msg = bytearray(data)
    msg.append(0x80)
    while (len(msg) % 64) != 56:
        msg.append(0)
    msg.extend(struct.pack("<Q", bit_len))

    for off in range(0, len(msg), 64):
        X = struct.unpack("<16I", msg[off:off+64])
        al, bl, cl, dl, el = h0, h1, h2, h3, h4
        ar, br, cr, dr, er = h0, h1, h2, h3, h4
        for j in range(80):
            r = j // 16
            t = (_rotl((al + _f(j, bl, cl, dl) + X[_RL[j]] + _KL[r]) & 0xFFFFFFFF, _SL[j]) + el) & 0xFFFFFFFF
            al, el, dl, cl, bl = el, dl, _rotl(cl, 10), bl, t

            t = (_rotl((ar + _f(79 - j, br, cr, dr) + X[_RR[j]] + _KR[r]) & 0xFFFFFFFF, _SR[j]) + er) & 0xFFFFFFFF
            ar, er, dr, cr, br = er, dr, _rotl(cr, 10), br, t

        t  = (h1 + cl + dr) & 0xFFFFFFFF
        h1 = (h2 + dl + er) & 0xFFFFFFFF
        h2 = (h3 + el + ar) & 0xFFFFFFFF
        h3 = (h4 + al + br) & 0xFFFFFFFF
        h4 = (h0 + bl + cr) & 0xFFFFFFFF
        h0 = t
    return struct.pack("<5I", h0, h1, h2, h3, h4)

def hash160(pubkey: bytes) -> bytes:
    return ripemd160(hashlib.sha256(pubkey).digest())

# --- BIP-173 Bech32 (SegWit v0 P2WPKH) ---
_BECH32_CHARSET = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

def _bech32_polymod(values):
    gen = [0x3B6A57B2, 0x26508E6D, 0x1EA119FA, 0x3D4233DD, 0x2A1462B3]
    chk = 1
    for v in values:
        b = chk >> 25
        chk = ((chk & 0x1FFFFFF) << 5) ^ v
        for i in range(5):
            chk ^= gen[i] if ((b >> i) & 1) else 0
    return chk

def _bech32_hrp_expand(hrp):
    return [ord(x) >> 5 for x in hrp] + [0] + [ord(x) & 31 for x in hrp]

def _convertbits(data, frombits, tobits, pad=True):
    acc = 0
    bits = 0
    ret = []
    maxv = (1 << tobits) - 1
    for v in data:
        acc = (acc << frombits) | v
        bits += frombits
        while bits >= tobits:
            bits -= tobits
            ret.append((acc >> bits) & maxv)
    if pad and bits:
        ret.append((acc << (tobits - bits)) & maxv)
    return ret

def segwit_v0_address(hrp: str, prog: bytes) -> str:
    data = [0] + _convertbits(prog, 8, 5, True)
    chk = _bech32_polymod(_bech32_hrp_expand(hrp) + data + [0]*6) ^ 1
    checksum = [(chk >> 5 * (5 - i)) & 31 for i in range(6)]
    return hrp + "1" + "".join(_BECH32_CHARSET[d] for d in (data + checksum))

# --- Base58Check Compressed WIF ---
_B58_ALPHABET = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

def base58check(payload: bytes) -> str:
    chk = hashlib.sha256(hashlib.sha256(payload).digest()).digest()[:4]
    raw = payload + chk
    num = int.from_bytes(raw, "big")
    out = ""
    while num > 0:
        num, rem = divmod(num, 58)
        out = _B58_ALPHABET[rem] + out
    pad = 0
    for b in raw:
        if b == 0:
            pad += 1
        else:
            break
    return ("1" * pad) + out

def privkey_to_wif(priv32: bytes) -> str:
    # 0x80 mainnet prefix + 32-byte privkey + 0x01 compressed pubkey flag
    return base58check(b"\x80" + priv32 + b"\x01")

def self_test():
    # Official Bitcoin test vector: private key = 1
    priv1 = (1).to_bytes(32, "big")
    pub1 = bytes.fromhex("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
    h160 = hash160(pub1)
    assert h160.hex() == "751e76e8199196d454941c45d1b3a323f1433bd6", f"hash160 mismatch: {h160.hex()}"
    addr = segwit_v0_address("bc", h160)
    assert addr == "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4", f"bech32 mismatch: {addr}"
    wif = privkey_to_wif(priv1)
    assert wif == "KwDiBf89QgGbjEhKnhXJuH7LrciVrZi3qYjgd9M7rFU73sVHnoWn", f"wif mismatch: {wif}"
    # Verify RIPEMD-160 against RFC 2286 empty-string vector too.
    assert ripemd160(b"").hex() == "9c1185a5c5e9fc54612808977ee8f548b2258d31", "ripemd160 empty vector failed"
    assert ripemd160(b"abc").hex() == "8eb208f7e05d987a9b044a8e98c6b087f15a0bfc", "ripemd160 abc vector failed"

mode = sys.argv[1]
self_test()

if mode == "--self-test":
    print("SELF_TEST_OK")
    sys.exit(0)

if mode == "--build":
    # Read OpenSSL `ec -conv_form compressed -text -noout` from file arg (avoids heredoc stdin collision).
    with open(sys.argv[2], "r", encoding="utf-8") as fh:
        text = fh.read()
    def extract_hex(label):
        lines = text.splitlines()
        for i, line in enumerate(lines):
            if line.strip() == label:
                chunks = []
                for j in range(i + 1, len(lines)):
                    s = lines[j].strip()
                    if not s or not all(c in "0123456789abcdefABCDEF:" for c in s):
                        break
                    chunks.append(s.replace(":", ""))
                return "".join(chunks)
        raise SystemExit(f"failed to parse '{label}' from OpenSSL output")

    priv_hex = extract_hex("priv:")
    # OpenSSL DER integer encoding may prepend a 0x00 byte when MSB is set.
    if len(priv_hex) == 66 and priv_hex.startswith("00"):
        priv_hex = priv_hex[2:]
    priv_hex = priv_hex.rjust(64, "0")
    pub_hex = extract_hex("pub:")
    if len(priv_hex) != 64:
        raise SystemExit(f"unexpected privkey hex length: {len(priv_hex)}")
    if len(pub_hex) != 66 or pub_hex[:2] not in ("02", "03"):
        raise SystemExit(f"unexpected compressed pubkey: len={len(pub_hex)} prefix={pub_hex[:2]}")

    priv_bytes = bytes.fromhex(priv_hex)
    pub_bytes = bytes.fromhex(pub_hex)
    # secp256k1 order n
    n = 0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141
    priv_int = int.from_bytes(priv_bytes, "big")
    if not (1 <= priv_int < n):
        raise SystemExit("invalid secp256k1 private scalar out of range")

    h160 = hash160(pub_bytes)
    addr = segwit_v0_address("bc", h160)
    wif = privkey_to_wif(priv_bytes)

    doc = {
        "format": "P2WPKH (Native SegWit v0, single-use)",
        "network": "bitcoin-mainnet",
        "address": addr,
        "hash160": h160.hex(),
        "pubkey_compressed": pub_hex,
        "privkey_hex": priv_hex,
        "wif": wif,
        "created_at": datetime.now(timezone.utc).isoformat(),
        "note": "Do NOT reuse this address after spending. Migrate to a post-quantum Bitcoin address type (e.g. BIP-360 bc1z...) once activated on mainnet.",
    }
    print(json.dumps(doc, indent=2))
PY
}

cmd_decrypt() {
  [[ -f "$ENC_FILE" ]] || die "No encrypted wallet found at $ENC_FILE"
  local pass=""
  read -r -s -p "Enter wallet passphrase: " pass || true
  echo ""
  [[ -n "$pass" ]] || die "Passphrase cannot be empty."

  local pass_tmp
  pass_tmp="$(mktemp)"
  TMP_FILES+=("$pass_tmp")
  chmod 600 "$pass_tmp"
  printf '%s' "$pass" > "$pass_tmp"

  openssl enc -d -aes-256-cbc -pbkdf2 -iter "$PBKDF2_ITERS" -md sha512 \
    -in "$ENC_FILE" -pass "file:$pass_tmp"
  echo ""
}

cmd_create() {
  if [[ -f "$ENC_FILE" ]]; then
    warn "An encrypted wallet already exists at $ENC_FILE."
    warn "Refusing to overwrite it (you could lose funds sent to it!)."
    echo "Existing public address: $(cat "$ADDR_FILE" 2>/dev/null || echo 'unknown')"
    echo "To view/decrypt it: bash $0 --decrypt"
    exit 1
  fi

  info "Running built-in cryptography & BIP-173 Bech32 self-tests..."
  run_encoder_py --self-test >/dev/null
  ok "Self-tests passed (verified against privkey=1 -> bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4)."

  echo ""
  warn "Choose a STRONG passphrase to encrypt your wallet private key at rest."
  warn "You will need this passphrase to ever spend coins mined to this address."
  local pass1="" pass2=""
  read -r -s -p "New wallet passphrase (min 12 chars): " pass1 || true
  echo ""
  if [[ ${#pass1} -lt 12 ]]; then
    die "Passphrase must be at least 12 characters."
  fi
  read -r -s -p "Confirm passphrase: " pass2 || true
  echo ""
  [[ "$pass1" == "$pass2" ]] || die "Passphrases do not match."

  mkdir -p "$WALLET_DIR"
  chmod 700 "$WALLET_DIR"

  local key_tmp ec_tmp json_tmp pass_tmp
  key_tmp="$(mktemp)"
  ec_tmp="$(mktemp)"
  json_tmp="$(mktemp)"
  pass_tmp="$(mktemp)"
  TMP_FILES+=("$key_tmp" "$ec_tmp" "$json_tmp" "$pass_tmp")
  chmod 600 "$key_tmp" "$ec_tmp" "$json_tmp" "$pass_tmp"
  printf '%s' "$pass1" > "$pass_tmp"

  info "Generating fresh secp256k1 keypair using OpenSSL CSPRNG..."
  openssl ecparam -name secp256k1 -genkey -noout -out "$key_tmp"
  openssl ec -in "$key_tmp" -conv_form compressed -text -noout > "$ec_tmp" 2>/dev/null
  rm -f -- "$key_tmp"
  run_encoder_py --build "$ec_tmp" > "$json_tmp"
  rm -f -- "$ec_tmp"

  local addr
  addr="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["address"])' "$json_tmp")"

  # Encrypt with AES-256-CBC + PBKDF2-SHA512 (600k iterations).
  openssl enc -aes-256-cbc -pbkdf2 -iter "$PBKDF2_ITERS" -md sha512 -salt \
    -in "$json_tmp" -out "$ENC_FILE" -pass "file:$pass_tmp"

  # Verify round-trip decryption before deleting plaintext temp file.
  local verify_addr
  verify_addr="$(openssl enc -d -aes-256-cbc -pbkdf2 -iter "$PBKDF2_ITERS" -md sha512 \
    -in "$ENC_FILE" -pass "file:$pass_tmp" \
    | python3 -c 'import json,sys; print(json.load(sys.stdin)["address"])')"
  [[ "$verify_addr" == "$addr" ]] || die "Round-trip decryption verification failed!"

  rm -f -- "$json_tmp" "$pass_tmp"

  printf '%s\n' "$addr" > "$ADDR_FILE"
  chmod 400 "$ENC_FILE"
  chmod 644 "$ADDR_FILE"

  cat > "$README_FILE" <<EOF
BTC Lottery Miner — Encrypted Host Wallet
=========================================
Public Payout Address (safe to share with the miner LXC):
  $addr

Files (KEEP THIS DIRECTORY PRIVATE, chmod 700):
  wallet.json.enc  — Encrypted private key + WIF (AES-256-CBC, PBKDF2-SHA512, ${PBKDF2_ITERS} iters)
  address.txt      — Public bc1q... address only

Decrypt & inspect (never writes plaintext to disk):
  openssl enc -d -aes-256-cbc -pbkdf2 -iter ${PBKDF2_ITERS} -md sha512 -in $ENC_FILE

If you ever mine a block:
  1. Decrypt wallet.json.enc on an offline/trusted machine.
  2. Import the "wif" field into Sparrow Wallet, Electrum, or Bitcoin Core.
  3. Sweep 100% of the balance to a fresh address (never reuse this address).

Post-quantum note (Dec 2026):
  Bitcoin mainnet does not yet have active post-quantum signature schemes
  (BIP-360 / P2MR bc1z... and Waystone/SHRINCS are still proposals). Using a
  single-use bc1q... (P2WPKH) address keeps your public key hidden behind
  HASH160 until spend time, which is the safest spendable option today.
  When Bitcoin activates PQ addresses, move any funds immediately.

CRITICAL BACKUP:
  Back up wallet.json.enc (and remember your passphrase!) OUTSIDE this
  HP Mini PC (e.g. USB drive, password manager, encrypted cloud backup).
  If the SSD fails without a backup, the private key is lost forever.
EOF
  chmod 600 "$README_FILE"

  echo ""
  echo "=========================================================="
  ok "Encrypted Bitcoin wallet created safely on Proxmox host!"
  echo "=========================================================="
  echo "  Public payout address: $addr"
  echo "  Encrypted key file:    $ENC_FILE (chmod 400)"
  echo "  Notes & instructions:  $README_FILE"
  echo ""
  warn "IMPORTANT:"
  echo "  1. The mining LXC ONLY receives the public bc1q... address — NEVER the key."
  echo "  2. Back up $ENC_FILE (and your passphrase) off this Mini PC."
  echo "  3. To verify you can decrypt it later: bash $0 --decrypt"
  echo ""
}

require_tools
case "${1:-}" in
  --self-test) run_encoder_py --self-test ;;
  --decrypt)   cmd_decrypt ;;
  --address)   [[ -f "$ADDR_FILE" ]] || die "No address found at $ADDR_FILE"; cat "$ADDR_FILE" ;;
  "")          cmd_create ;;
  *)           die "Unknown flag: $1 (use --decrypt, --address, or --self-test)" ;;
esac
