#!/usr/bin/env bash

# bash, not sh: pipefail is not POSIX, and dash (/bin/sh on Debian and Ubuntu) rejects it.
set -euxo pipefail

# Stores the same artifact as the sibling wasm.sh: the wasm `just build-cw-ics08-wasm-eth`
# built from this checkout. Paths are anchored so the script works from anywhere.
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
ARTIFACT="$SCRIPT_DIR/../../artifacts/cw_ics08_wasm_eth.wasm"

CONTAINER_NAME="ibc-wasm-simd"

if [ ! -f "$ARTIFACT" ]; then
  echo "missing optimized artifact: $ARTIFACT" >&2
  echo "run just build-cw-ics08-wasm-eth first" >&2
  exit 1
fi

. "$SCRIPT_DIR/wasm_checksum.sh"

# Generate proposal.json locally
write_store_code_proposal "$ARTIFACT" eth-light-client "cw-ics08-wasm ethereum light client" /tmp/proposal.json

# Copy proposal.json into container
docker cp /tmp/proposal.json $CONTAINER_NAME:/root/proposal.json

# Submit governance proposal
docker exec $CONTAINER_NAME simd tx gov submit-proposal /root/proposal.json \
  --from test1 --keyring-backend test --gas 200000000 --fees 200000000stake \
  --chain-id test-ibc-eth -y

sleep 5

# Vote yes (use test account which has staking power as validator)
docker exec $CONTAINER_NAME simd tx gov vote 1 yes \
  --from test --keyring-backend test --fees 1000stake \
  --chain-id test-ibc-eth -y

echo "Waiting 35s for proposal to pass..."
sleep 35

# The checksum of the wasm just proposed, not the first entry of the chain's list: that list is
# sorted by checksum, so its first entry can be another wasm (see wasm_checksum.sh).
CHECKSUM=$(wasm_checksum_from_proposal /tmp/proposal.json)
if ! docker exec $CONTAINER_NAME simd q ibc-wasm checksums -o json \
  | jq -e --arg checksum "$CHECKSUM" '(.checksums // []) | index($checksum) != null' >/dev/null; then
  echo "ERROR: computed wasm checksum $CHECKSUM was not stored on-chain" >&2
  echo "       Check the proposal status in $CONTAINER_NAME before using this checksum." >&2
  exit 1
fi

echo ""
echo "=== Wasm code stored successfully ==="
echo "Checksum: 0x$CHECKSUM"
