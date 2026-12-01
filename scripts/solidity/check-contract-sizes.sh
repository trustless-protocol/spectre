#!/usr/bin/env bash
# Fails when a contract built from contracts/ comes within MIN_SIZE_MARGIN bytes of a code
# size limit Ethereum mainnet enforces: 24,576 bytes of runtime code (EIP-170) and
# 49,152 bytes of initcode (EIP-3860).
#
# ICS26Router is close to the runtime limit. A change that pushes a contract over it
# compiles and passes review, and is found only when the deployment fails. This check
# fails earlier, while there are still MIN_SIZE_MARGIN bytes left.
#
# The limits are constants here, not forge's margins: forge measures against the
# limits of foundry.toml's evm_version, which can be set to a fork with larger ones.
#
# The initcode size is the creation code alone. A deployment appends the constructor
# arguments, and EIP-3860 counts them too. SpectreClient's include the source chain's
# whole validator set, 224 bytes per validator, so its real initcode margin is smaller
# than the one printed here.
#
# The sizes come from a fresh build of contracts/ and what it imports, into a
# temporary directory: out/ and cache/ are left alone, and neither the test files nor
# the git-ignored generated verifiers are needed. With via_ir, bytecode can depend on
# which files are compiled together; this build's sizes equal those of a clean
# `forge build` of the whole repository for every contract it reports (checked when
# the script was added).
#
#   ./scripts/solidity/check-contract-sizes.sh                     # MIN_SIZE_MARGIN=64
#   MIN_SIZE_MARGIN=0 ./scripts/solidity/check-contract-sizes.sh   # only fail over a limit
#
# Exit status: 0 within the limits, 1 when a contract is below the margin, 2 when the
# check could not run.
set -euo pipefail

cd "$(dirname "$0")/../.."
MIN_SIZE_MARGIN=${MIN_SIZE_MARGIN:-64}
readonly RUNTIME_LIMIT=24576 # EIP-170
readonly INITCODE_LIMIT=49152 # EIP-3860

fail_to_run() {
    echo "check-contract-sizes: $1" >&2
    exit 2
}

[[ "$MIN_SIZE_MARGIN" =~ ^[0-9]+$ ]] ||
    fail_to_run "MIN_SIZE_MARGIN must be a whole number of bytes, got '$MIN_SIZE_MARGIN'"
MIN_SIZE_MARGIN=$((10#$MIN_SIZE_MARGIN)) # base 10, also with leading zeros
command -v forge >/dev/null || fail_to_run "forge is not installed"
command -v jq >/dev/null || fail_to_run "jq is not installed"

build_dir=$(mktemp -d)
trap 'rm -rf "$build_dir"' EXIT

# --force compiles every file in this run instead of reusing a cached artifact. forge
# exits non-zero when a contract is over a limit of the configured fork, after printing
# the report, so its status is not the verdict: the report is.
forge_status=0
forge build --force --sizes --json --out "$build_dir/out" --cache-path "$build_dir/cache" contracts \
    >"$build_dir/build.jsonl" 2>"$build_dir/build.err" || forge_status=$?

# stdout holds JSON: the size report (contract name -> sizes) or, when compilation
# fails, solc's output with its errors. Other failures, such as a bad configuration,
# are text on stderr. The report is picked out by its shape, so any other JSON value a
# later forge prints next to it is ignored.
report=$(jq -c 'select(type == "object" and length > 0 and all(.[]; type == "object"
    and (.runtime_size | type) == "number" and (.init_size | type) == "number"))' \
    "$build_dir/build.jsonl" 2>/dev/null || true)
if [ -z "$report" ] || [ "$(jq -s 'length' <<<"$report")" != 1 ]; then
    jq -r 'select(type == "object" and has("errors")) | .errors[] | select(.severity == "error")
        | .formattedMessage' "$build_dir/build.jsonl" >&2 2>/dev/null || true
    cat "$build_dir/build.err" >&2
    fail_to_run "forge build printed no size report (exit status $forge_status)"
fi

# One row per contract, least runtime margin first: name, runtime size, initcode size.
rows=$(jq -r --argjson runtime_limit "$RUNTIME_LIMIT" '
    to_entries
    | sort_by($runtime_limit - .value.runtime_size, .key)
    | .[]
    | [.key, .value.runtime_size, .value.init_size]
    | @tsv' <<<"$report")
[ -n "$rows" ] || fail_to_run "the size report lists no contract"

# "<what>: <size> bytes, <n> over the <eip> limit of <limit>", or the margin when under it
describe() {
    local what=$1 size=$2 limit=$3 eip=$4
    if ((size > limit)); then
        echo "$what: $size bytes, $((size - limit)) over the $eip limit of $limit"
    else
        echo "$what: $size bytes, margin $((limit - size)) to the $eip limit of $limit (minimum $MIN_SIZE_MARGIN)"
    fi
}

printf '%-28s %8s %8s %9s %8s\n' "contract" "runtime" "margin" "initcode" "margin"
failures=()
while IFS=$'\t' read -r name runtime_size init_size; do
    runtime_margin=$((RUNTIME_LIMIT - runtime_size))
    init_margin=$((INITCODE_LIMIT - init_size))
    printf '%-28s %8d %8d %9d %8d\n' "$name" "$runtime_size" "$runtime_margin" "$init_size" "$init_margin"
    if ((runtime_margin < MIN_SIZE_MARGIN)); then
        failures+=("$(describe "$name runtime code" "$runtime_size" "$RUNTIME_LIMIT" EIP-170)")
    fi
    if ((init_margin < MIN_SIZE_MARGIN)); then
        failures+=("$(describe "$name initcode" "$init_size" "$INITCODE_LIMIT" EIP-3860)")
    fi
done <<<"$rows"

if ((${#failures[@]} > 0)); then
    echo >&2
    for failure in "${failures[@]}"; do
        echo "check-contract-sizes: $failure" >&2
    done
    exit 1
fi
echo "All contracts are at least $MIN_SIZE_MARGIN bytes below the EIP-170 and EIP-3860 limits."
