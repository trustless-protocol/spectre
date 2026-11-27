#!/bin/sh
set -eu

if [ "$#" -ne 3 ]; then
  echo "usage: $0 <optimized.wasm> <proposal-title> <summary>" >&2
  exit 2
fi

artifact_path="$1"
proposal_title="$2"
proposal_summary="$3"
if [ ! -f "$artifact_path" ]; then
  echo "missing optimized artifact: $artifact_path" >&2
  # cw_ics08_wasm_<client>.wasm is what `just build-cw-ics08-wasm-<client>` writes.
  echo "build it first: just build-$(basename "$artifact_path" .wasm | tr '_' '-')" >&2
  exit 1
fi

. ./scripts/local/gaiad_binary.sh
. ./scripts/local/wasm_checksum.sh

chain_id="test-ibc-eth"
keyring="test"
# The shared voting helpers use uppercase shell variables. Keep the local names
# above for this script's own CLI calls and initialise the helpers explicitly.
CHAIN_ID=$chain_id
KEYRING=$keyring
write_store_code_proposal "$artifact_path" "$proposal_title" "$proposal_summary" proposal.json

"$GAIAD" tx gov submit-proposal proposal.json \
  --from val1 \
  --home "$HOME/.gaia" \
  --chain-id "$chain_id" \
  --keyring-backend "$keyring" \
  --gas 200000000 \
  --gas-prices 1stake \
  -y

sleep 5
proposal_id="$(
  "$GAIAD" q gov proposals -o json \
    | jq -r '.proposals | sort_by(.id | tonumber) | last | .id'
)"
sleep 5
vote_default_validators "$proposal_id"

checksum="$(wasm_checksum_from_proposal proposal.json)"
# The local Cosmos network produces a block roughly every 30 seconds and its
# governance voting period is one minute.  Poll the chain rather than assuming
# a fixed delay, so this works reliably on slower developer machines too.
for _ in $(seq 1 45); do
  if wasm_checksum_is_stored "$checksum"; then
    echo "Checksum: 0x$checksum"
    exit 0
  fi
  sleep 2
done

assert_wasm_checksum_stored "$checksum"
echo "Checksum: 0x$checksum"
