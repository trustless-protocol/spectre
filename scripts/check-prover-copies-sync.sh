#!/usr/bin/env bash
# Fails if the relayer's copies of spectre-prover's input checks drifted from the
# spectre-prover repository they are copied from.
#
# The relayer imports nothing from spectre-prover. It keeps two copies so that it can
# decide before sending anything:
#
#   relayer/proverclient/circuit_encoding.go   witness/circuit_encoding.go
#       CheckCircuitEncoding: signature selection skips a signer the circuit cannot
#       prove. If the prover tightens the check and the copy lags, the relayer selects a
#       signer the prover rejects with INVALID_ARGUMENT, a permanent failure that repeats
#       on every attempt (the stuck quorum of #579).
#   relayer/proverclient/dummy_keys.go          witness/dummy.go, witness/buckets.go
#       The padding-key derivation behind DummyKeySlot. If the seed changes and the copy
#       lags, the relayer's warning about validators using a padding key silently stops.
#
# Both sides pin the same tests, but each repository's tests only see its own copy, so a
# change made on one side passes there. This script compares them across the two:
#
#   - circuit_encoding.go from `import (` on, and circuit_encoding_test.go after the
#     package line: byte for byte;
#   - paddingSeedFmt with witness.dummySeedFmt, and paddingBuckets with
#     witness.SupportedBuckets;
#   - the paddingKeyVectors table of known answers in both dummy-key tests.
#
# The proto the relayer is generated from is checked by check-prover-proto-sync.sh.
#
#   PROVER_DIR=../prover ./scripts/check-prover-copies-sync.sh
set -euo pipefail

cd "$(dirname "$0")/.."
PROVER_DIR=${PROVER_DIR:-../prover}
relayer=relayer/proverclient
prover=$PROVER_DIR/witness

for f in "$relayer/circuit_encoding.go" "$relayer/circuit_encoding_test.go" "$relayer/dummy_keys.go" \
    "$relayer/dummy_keys_test.go" "$prover/circuit_encoding.go" "$prover/circuit_encoding_test.go" \
    "$prover/dummy.go" "$prover/buckets.go" "$prover/dummy_key_test.go"; do
    [ -f "$f" ] || { echo "check-prover-copies-sync: missing $f" >&2; exit 2; }
done

failed=0
report() {
    echo "check-prover-copies-sync: $1 drifted from spectre-prover ($PROVER_DIR)" >&2
    failed=1
}

# Everything from the import block on: the header comment above it says where the copy
# comes from, and differs on purpose.
from_import() { awk '/^import \(/{body=1} body' "$1"; }
# Everything after the package line.
after_package() { awk 'body; /^package /{body=1}' "$1"; }
# The value of `<decl> <name> = <value>` (const or var), as written.
value_of() { sed -n -E "s/^(const|var) $2 = (.*)$/\\2/p" "$1"; }
# The table of known answers: from its declaration to the closing brace.
vectors() { awk '/^var paddingKeyVectors = /{body=1} body{print} body && /^}$/{exit}' "$1"; }

diff -u <(from_import "$prover/circuit_encoding.go") <(from_import "$relayer/circuit_encoding.go") ||
    report "CheckCircuitEncoding ($relayer/circuit_encoding.go)"
diff -u <(after_package "$prover/circuit_encoding_test.go") <(after_package "$relayer/circuit_encoding_test.go") ||
    report "the CheckCircuitEncoding test table ($relayer/circuit_encoding_test.go)"

seed_prover=$(value_of "$prover/dummy.go" dummySeedFmt)
seed_relayer=$(value_of "$relayer/dummy_keys.go" paddingSeedFmt)
if [ -z "$seed_prover" ] || [ "$seed_prover" != "$seed_relayer" ]; then
    echo "  witness.dummySeedFmt = ${seed_prover:-<not found>}, paddingSeedFmt = ${seed_relayer:-<not found>}" >&2
    report "the padding seed ($relayer/dummy_keys.go paddingSeedFmt)"
fi
buckets_prover=$(value_of "$prover/buckets.go" SupportedBuckets)
buckets_relayer=$(value_of "$relayer/dummy_keys.go" paddingBuckets)
if [ -z "$buckets_prover" ] || [ "$buckets_prover" != "$buckets_relayer" ]; then
    echo "  witness.SupportedBuckets = ${buckets_prover:-<not found>}, paddingBuckets = ${buckets_relayer:-<not found>}" >&2
    report "the bucket family ($relayer/dummy_keys.go paddingBuckets)"
fi
vectors_prover=$(vectors "$prover/dummy_key_test.go")
vectors_relayer=$(vectors "$relayer/dummy_keys_test.go")
if [ -z "$vectors_prover" ]; then
    report "the padding-key vectors (no paddingKeyVectors in $prover/dummy_key_test.go)"
elif ! diff -u <(echo "$vectors_prover") <(echo "$vectors_relayer"); then
    report "the padding-key vectors ($relayer/dummy_keys_test.go paddingKeyVectors)"
fi

if [ "$failed" -ne 0 ]; then
    echo "check-prover-copies-sync: copy spectre-prover's version over the relayer's (keeping the header comment and package name)," >&2
    echo "then run go test -race ./proverclient (from relayer/)" >&2
    exit 1
fi
echo "check-prover-copies-sync: the relayer's copies match $PROVER_DIR"
