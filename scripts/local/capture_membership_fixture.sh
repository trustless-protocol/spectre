#!/usr/bin/env bash
# Captures test/fixtures/membership/gaia_ibc_v2_packet.json: ICS-23 proofs from a
# running gaia node, which test/light-clients/spectre/MembershipRealChainProofTest.t.sol
# checks Membership.sol against (#599 MB-01).
#
# It starts a throwaway single-node gaia chain in a temporary directory, on its own
# ports, and:
#
#   1. creates an 07-tendermint client of a counterparty that does not exist (the
#      client and consensus state come from relayer/membershipfixture client-json);
#   2. registers a counterparty for it (IBC v2), the step that lets packets be sent,
#      and deletes its client creator, as create-clients-cosmos does (#613 11.1);
#   3. sends PACKETS IBC v2 transfers through it, so the ibc store holds real packet
#      commitments, none of them received or acknowledged;
#   4. runs relayer/membershipfixture capture, which proves the commitment of packet
#      SEQUENCE and the absence of its receipt the way the relayer does, checks both
#      with ibc-go's verifier, and writes the fixture.
#
# The node is stopped and the directory removed on exit. Nothing else is touched.
#
#   GAIAD=/path/to/gaiad ./scripts/local/capture_membership_fixture.sh [out.json]
#
# GAIAD must be built with ibc-go v10.1 or later (IBC v2 and delete-client-creator).
# PACKETS (default 8) and SEQUENCE (default 4) choose the packets; RPC_PORT, P2P_PORT
# and GRPC_PORT (36657, 36656, 39090) keep it off a devnet's ports.
set -euo pipefail

cd "$(dirname "$0")/../.."
OUT=${1:-test/fixtures/membership/gaia_ibc_v2_packet.json}
GAIAD=${GAIAD:-gaiad}
PACKETS=${PACKETS:-8}
SEQUENCE=${SEQUENCE:-4}
RPC_PORT=${RPC_PORT:-36657}
P2P_PORT=${P2P_PORT:-36656}
GRPC_PORT=${GRPC_PORT:-39090}
CHAIN_ID=spectre-membership-fixture-1
CLIENT_ID=07-tendermint-0
RECEIVER=0x00000000000000000000000000000000000000aa

command -v "$GAIAD" >/dev/null || { echo "capture-membership-fixture: $GAIAD not found (set GAIAD)" >&2; exit 2; }
((SEQUENCE >= 1 && SEQUENCE <= PACKETS)) || { echo "capture-membership-fixture: SEQUENCE must be 1..PACKETS" >&2; exit 2; }

work=$(mktemp -d)
home=$work/home
node_pid=""
cleanup() {
    if [ -n "$node_pid" ]; then
        kill "$node_pid" 2>/dev/null || true
        wait "$node_pid" 2>/dev/null || true
    fi
    rm -rf "$work"
}
trap cleanup EXIT

rpc=tcp://127.0.0.1:$RPC_PORT
if curl -s --max-time 1 "http://127.0.0.1:$RPC_PORT/status" >/dev/null; then
    echo "capture-membership-fixture: something already answers on port $RPC_PORT (set RPC_PORT)" >&2
    exit 2
fi

# Sets key = value inside [section] of a TOML file (section "" is the top level).
toml_set() {
    python3 -I - "$1" "$2" "$3" "$4" <<'EOF'
import sys
path, want_section, key, value = sys.argv[1:]
lines = open(path).read().split("\n")
section, done = "", False
for i, line in enumerate(lines):
    s = line.strip()
    if s.startswith("[") and s.endswith("]"):
        section = s[1:-1].strip()
    elif section == want_section and s.split("=", 1)[0].strip() == key and not s.startswith("#"):
        lines[i], done = f"{key} = {value}", True
if not done:
    sys.exit(f"{key} not found in [{want_section}] of {path}")
open(path, "w").write("\n".join(lines))
EOF
}

echo "Building relayer/membershipfixture"
(cd relayer && go build -o "$work/membershipfixture" ./membershipfixture)

echo "Starting a throwaway gaia node ($("$GAIAD" version --long 2>/dev/null | grep -E 'ibc-go/v10@' | sed 's/^- //'))"
"$GAIAD" init fixture --chain-id "$CHAIN_ID" --home "$home" >/dev/null 2>&1
"$GAIAD" keys add val --keyring-backend test --home "$home" >/dev/null 2>&1
address=$("$GAIAD" keys show val -a --keyring-backend test --home "$home")
"$GAIAD" genesis add-genesis-account "$address" 100000000000000stake --home "$home" >/dev/null
"$GAIAD" genesis gentx val 1000000000stake --chain-id "$CHAIN_ID" --keyring-backend test --home "$home" >/dev/null 2>&1
"$GAIAD" genesis collect-gentxs --home "$home" >/dev/null 2>&1
toml_set "$home/config/config.toml" consensus timeout_commit '"300ms"'
toml_set "$home/config/config.toml" rpc laddr "\"$rpc\""
toml_set "$home/config/config.toml" rpc pprof_laddr '""'
toml_set "$home/config/config.toml" p2p laddr "\"tcp://127.0.0.1:$P2P_PORT\""
toml_set "$home/config/app.toml" "" minimum-gas-prices '"1stake"'
toml_set "$home/config/app.toml" api enable false
toml_set "$home/config/app.toml" grpc address "\"127.0.0.1:$GRPC_PORT\""
"$GAIAD" start --home "$home" >"$work/node.log" 2>&1 &
node_pid=$!

height() {
    curl -s --max-time 1 "http://127.0.0.1:$RPC_PORT/status" |
        python3 -I -c 'import json, sys; print(json.load(sys.stdin)["result"]["sync_info"]["latest_block_height"])' 2>/dev/null ||
        echo 0
}
wait_for_height() {
    for _ in $(seq 1 240); do
        if (($(height) >= $1)); then
            return 0
        fi
        kill -0 "$node_pid" 2>/dev/null || { tail -20 "$work/node.log" >&2; exit 1; }
        perl -e 'select(undef, undef, undef, 0.25)'
    done
    echo "capture-membership-fixture: the node did not reach height $1" >&2
    exit 1
}
wait_for_height 2

tx_flags=(--from val --keyring-backend test --home "$home" --chain-id "$CHAIN_ID" --node "$rpc"
    --gas auto --gas-adjustment 1.5 --gas-prices 1.5stake -y -o json)
# Broadcasts, then waits for the transaction to be included. Broadcast's code is
# CheckTx's: a transaction it rejects is never included, so that fails here, with
# the response. Code 0 only says CheckTx passed, so the delivered code is checked.
send_tx() {
    local out hash code
    out=$("$GAIAD" tx "$@" "${tx_flags[@]}" 2>&1) || { echo "$out" >&2; exit 1; }
    hash=$(tail -1 <<<"$out" | python3 -I -c '
import json, sys
response = json.load(sys.stdin)
if response.get("code", 0) != 0:
    sys.exit("capture-membership-fixture: CheckTx rejected the tx with code {}".format(response["code"]))
print(response["txhash"])
') || { echo "$out" >&2; exit 1; }
    for _ in $(seq 1 120); do
        code=$("$GAIAD" q tx "$hash" --node "$rpc" -o json 2>/dev/null |
            python3 -I -c 'import json, sys; print(json.load(sys.stdin)["code"])' 2>/dev/null || true)
        if [ -n "$code" ]; then
            [ "$code" = 0 ] || { echo "capture-membership-fixture: tx $hash failed with code $code" >&2; exit 1; }
            return 0
        fi
        perl -e 'select(undef, undef, undef, 0.25)'
    done
    echo "capture-membership-fixture: tx $hash was not included" >&2
    exit 1
}

"$work/membershipfixture" client-json "$work"
send_tx ibc client create "$work/client_state.json" "$work/consensus_state.json"
send_tx ibc client add-counterparty "$CLIENT_ID" 08-wasm-0 aWJj ""
send_tx ibc client delete-client-creator "$CLIENT_ID"
for _ in $(seq 1 "$PACKETS"); do
    # IBC v2 timeouts are in seconds; the CLI's default relative timeout is in nanoseconds
    send_tx ibc-transfer transfer transfer "$CLIENT_ID" "$RECEIVER" 1000stake \
        --absolute-timeouts --packet-timeout-timestamp "$(($(date +%s) + 3600))"
done
wait_for_height $(($(height) + 2))

mkdir -p "$(dirname "$OUT")"
"$work/membershipfixture" capture --rpc "http://127.0.0.1:$RPC_PORT" --client-id "$CLIENT_ID" \
    --sequence "$SEQUENCE" --out "$OUT" \
    --source "single-node gaia ($("$GAIAD" version --long 2>/dev/null | grep -E 'ibc-go/v10@|cosmos/cosmos-sdk@' |
        sed 's/^- //' | paste -sd ' ' -)), $PACKETS IBC v2 transfers through $CLIENT_ID, scripts/local/capture_membership_fixture.sh"
echo "Wrote $OUT"
