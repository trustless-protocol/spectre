# Spectre

**Spectre is an implementation of IBC v2, with the goal of bringing IBC beyond Cosmos.**

Since IBC was built specifically for Cosmos, it can only support Cosmos-to-Cosmos connections. The main problem is its verification component — the Tendermint light client is too heavy to execute on any other chain. To bring IBC to a non-Cosmos chain, we turn to **ZK**: instead of *executing* the Tendermint light client there, we **enforce its logic by verifying a ZK proof of the light-client circuit**. The circuit is carefully built so that it is relatively light-weight, keeping the proving process fast and cheap.

Spectre is built to drop in cleanly: it **integrates into the IBC stack you already run**, so any chain that adopts it should expect the same IBC UX it has today.

---

## Table of contents

- [Architecture](#architecture)
- [Build](#build)
- [Runbooks](#runbooks)
- [Prover artifacts](#prover-artifacts)
- [Logging](#logging)
- [Benchmark mode](#benchmark-mode)

---

## Architecture

![Spectre architecture](docs/assets/architecture.svg)

| Highlight | Summary |
|---|---|
| **Hybrid design** | Only the validators' Ed25519 signature check is proven in ZK. Header checks and the finality threshold stay in Solidity, which keeps the circuit small |
| **Static circuit with buckets** | One gnark Groth16 circuit per signer count N ∈ {4, 8, 16, 32, 64, 128}. Each N is a **bucket**; the prover picks the smallest bucket that fits the signers |
| **Split `updateClient`** | `updateConsensusState` rotates the trusted validator set. `updateApplicationState` advances the block state for each packet and is the cheap, frequent call |
| **Input binding** | The proof has a single public input, a hash of the inputs that the circuit and the contract share |
| **Standard IBC elsewhere** | Ethereum → Cosmos uses the standard `08-wasm` client, with no ZK proof. Only the light client on the non-Cosmos chain is re-designed |

Details are in the [Spectre documentation](https://docs.trustless.link/docs/spectre):
[overview](https://docs.trustless.link/docs/spectre/foundations/overview-of-spectre) ·
[design choices](https://docs.trustless.link/docs/spectre/implementation/design-choices) ·
[light client](https://docs.trustless.link/docs/spectre/implementation/light-client) ·
[optimizations](https://docs.trustless.link/docs/spectre/implementation/optimizations) ·
[relayer](https://docs.trustless.link/docs/spectre/implementation/relayer) ·
[benchmark](https://docs.trustless.link/docs/spectre/performance/benchmark).

## Build

### Requirements

| Tool | Version | Needed for |
|---|---|---|
| [Go](https://golang.org/) | The version in `relayer/go.mod` | Relayer |
| [Foundry](https://getfoundry.sh/) | | Contracts |
| [Bun](https://bun.sh/) | | Solidity dependencies (never npm or yarn) |
| [Just](https://github.com/casey/just) | | Build recipes |
| A [spectre-prover](https://github.com/decentrio/spectre-prover) checkout | `v0.2.0` | The prover service and the prover artifacts; see [Prover service](#prover-service) |

### Prover service

The relayer does not prove. It sends the signatures it selected to the prover
service, `proverd` from the
[spectre-prover](https://github.com/decentrio/spectre-prover) repository, over
gRPC, and waits for the proof. The relayer links neither gnark nor ecip-gnark.
The commands that prove (`start` with a Cosmos-sourced path, `update-client`,
`submit-misbehaviour`) need the prover's address:

| Flag / variable | Value |
|---|---|
| `--prover-addr` / `PROVER_ADDR` | `host:port` of `proverd`, for example `127.0.0.1:50060`. No scheme: the connection is plaintext gRPC with no authentication, so keep `proverd` on loopback or a private network |
| `--prover-vk-sha256` / `PROVER_VK_SHA256` | Optional. `N=<sha256>` per bucket (comma-separated in the variable): the prover's verifying key must have this digest, or the command refuses it. Take it from `n{N}_verifying_key` in the `provenance.json` of the build whose verifier is deployed; `scripts/local/check_prover_pairing.sh` prints the line. Unset, the relayer warns and does not check |

Such a command stops at startup, naming the address, when it is not set or when
nothing answers there within 10 minutes (`proverd` listens only once its keys are
loaded, which takes minutes; each failed attempt is logged meanwhile). It also stops when `proverd` proves on
another curve than the contracts verify: the proofs are Groth16 over BLS12-381,
672 bytes each, and `proverd` names its curve in `Info`. A `proverd` built
before the move from BN254 names none and is refused.

The circuit, the keys and the GPU backend belong to spectre-prover; its README
covers building and running it. In this repository:

- `scripts/local/run_prover.sh` builds and runs `proverd` from a spectre-prover
  checkout (`PROVER_REPO`, default `../prover`) with the keys
  `just build-prover-artifacts` published.
- `scripts/check-prover-proto-sync.sh` checks that the API copy the relayer
  builds from (`relayer/proverclient/proverpb/proto`) matches spectre-prover's.
- `scripts/check-prover-copies-sync.sh` checks the relayer's copies of
  spectre-prover's `CheckCircuitEncoding` and padding-key derivation.
  `just check-prover-sync` runs both.

spectre-prover pins two private forks, `decentrio/gnark` and
`decentrio/ecip-gnark`, which the Go proxy and the checksum database cannot
serve. Building it, which `just build-prover-artifacts` and `run_prover.sh` do,
needs this once:

```bash
go env -w GOPRIVATE='github.com/decentrio/*'
gh auth setup-git        # or any other git credential for github.com/decentrio
```

### Build and test

Run the build steps in this order on a fresh clone:

1. `bun install`: Solidity dependencies.
2. `just build-go-relayer`: `go build ./...` in `relayer/`.
3. `just build-prover-artifacts`: runs the setup tool of the spectre-prover
   checkout (`PROVER_REPO`, default `../prover`), which generates the **prover
   artifacts** of each bucket (`r1cs`, `pk`, `vk`) into `$PROVER_REPO/bin/n{N}/`,
   and writes `contracts/verifiers/Groth16Verifier_N4.sol` plus the smoke proof
   used by `Groth16OnchainProofTest`. Only N=4 is built by default, and the keys
   are gitignored there, so a fresh clone has none.
4. `just build-contracts`: `forge build`. This step needs the verifier from
   step 3, which is not checked in. The deploy scripts
   (`scripts/E2ETestDeploy.s.sol`, `scripts/E2ETestDeployL2.s.sol`) and two
   integration tests import it. Without it the build stops with
   `Source "contracts/verifiers/Groth16Verifier_N4.sol" not found`.

Tests and linters:

```bash
just test-foundry            # all Solidity tests
just test-go-relayer         # all Go relayer tests
just lint                    # solidity + go + buf (`just lint-rust` is separate)
```

`just --list` shows every recipe, including the per-L2 wasm builds, the attestor
services and Slither.

## Runbooks

| Document | Covers |
|---|---|
| [docs/runbooks/E2E_LOCAL.md](docs/runbooks/E2E_LOCAL.md) | Bringing up Cosmos↔Ethereum, Cosmos↔OP, Cosmos↔Arbitrum and Cosmos↔Base; sending test packets in both directions; the signing-key rules when several relayer processes run side by side; the failures each step can produce |
| [docs/runbooks/E2E_TESTNET.md](docs/runbooks/E2E_TESTNET.md) | Relaying against a public L2 testnet (OP Sepolia, Arbitrum Sepolia, Base Sepolia): values to fill in by hand, provider limits |
| [docs/runbooks/L2_CLIENTS.md](docs/runbooks/L2_CLIENTS.md) | The CosmWasm clients for OP, Base and Arbitrum: client state and profile, attestor rotation, the signed update contract, provisional attestations, validation |
| [docs/runbooks/PRODUCTION_DEPLOYMENT.md](docs/runbooks/PRODUCTION_DEPLOYMENT.md) | The production AccessManager deployment scripts: governance timelock, escrow launch gate, scheduled light-client provisioning. Read it before using those scripts |
| [docs/runbooks/ATTESTOR.md](docs/runbooks/ATTESTOR.md) | Operating and recovering the attestor services |
| [docs/runbooks/MISBEHAVIOUR.md](docs/runbooks/MISBEHAVIOUR.md) | Responding to misbehaviour (equivocation) on the Cosmos chain |
| [docs/runbooks/ERC20_LOCKBOX_ADAPTER.md](docs/runbooks/ERC20_LOCKBOX_ADAPTER.md) | Deploying and operating an ERC20 lockbox adapter |

## Prover artifacts

GPU proving is a setting of the prover service, not of the relayer: see the
spectre-prover README.

### Regenerating prover artifacts

**Regenerating prover artifacts changes the verifying key.** After any
regeneration, every deployed `Groth16Verifier_N{N}` must be redeployed and
registered again with `SignatureVerifier.setBucket(...)`, or every proof fails
on-chain. Do not regenerate for a live deployment before that redeploy is agreed.

| Path | Behavior |
|---|---|
| `just build-prover-artifacts` (`scripts/solidity/build-prover-artifacts.sh`) | The supported path. Covers the configured buckets (N4 by default). Generates into ignored staging (`.artifacts/solidity/prover`), smoke-tests it, checks that the staged set is complete, publishes it (including the smoke proof used by `Groth16OnchainProofTest`) and records provenance. Does nothing when every artifact exists, unless `--force` is passed. It does not pass `-tags=icicle`, so it cannot use the GPU backend |
| spectre-prover's `cmd/setup-circuits <keys> <verifiers>`, run directly | Writes into the directories it is given. Keeps a bucket that already has keys unless `-force` is passed |

### Chains that can verify a proof

The generated verifiers check a Groth16 proof over BLS12-381 with two of the
EIP-2537 precompiles: multi-scalar multiplication at `0x0c` and the pairing
check at `0x0f`. Ethereum has them since Pectra; another EVM chain may not. On
a chain without them no proof can be checked, so `SignatureVerifier` refuses to
deploy there (`MissingBLS12Precompiles()`) and a generated verifier reverts for
every proof.

Ask the chain before deploying to it:

```bash
# The pairing of two points at infinity is 1, and zero times the point at infinity is that
# point (128 zero bytes). A chain without the precompiles answers 0x to both.
cast call --rpc-url <rpc> 0x000000000000000000000000000000000000000f --data 0x$(printf '0%.0s' {1..768})
cast call --rpc-url <rpc> 0x000000000000000000000000000000000000000c --data 0x$(printf '0%.0s' {1..320})
```

A `forge script` run without `--broadcast` cannot tell: it executes the
deployment with forge's own precompiles, whatever the chain behind `--rpc-url`
has, and reports success. The deployment transaction itself fails.

## Logging

Every log line of the relayer carries a level, so a log viewer can filter and
alert on it. The two settings are global flags, accepted by every subcommand.
Each has an environment variable; the flag takes precedence.

```bash
./relayer start --config config.json --log-level warn --log-format json

# The same, with environment variables
RELAYER_LOG_LEVEL=debug RELAYER_LOG_FORMAT=console ./relayer start --config config.json
```

| Flag / variable | Values | Default |
|---|---|---|
| `--log-level` / `RELAYER_LOG_LEVEL` | `debug`, `info`, `warn`, `error` | `info` |
| `--log-format` / `RELAYER_LOG_FORMAT` | `json`, `console`, `auto` | `auto`: `console` on a terminal, `json` otherwise |

URLs in log lines are reduced to `scheme://host`: providers put API keys in the
path or query.

The notes for operators (where the variables are read from, the JSON fields,
failed commands) are in
[docs/runbooks/E2E_LOCAL.md](docs/runbooks/E2E_LOCAL.md#relayer-logs).

## Benchmark mode

Benchmark mode adds gas and timing lines for every transaction, so one
end-to-end run can be compared with another without a rebuild. It is off by
default. Either the flag or the environment variable turns it on:

```bash
./relayer start --config config.json --benchmark

RELAYER_BENCHMARK=1 ./relayer start --config config.json
```

At startup the relayer logs
`[bench] enabled: detailed gas/timing logs are active`.

| Prefix | Emitted | Fields |
|---|---|---|
| `[bench] eth` | Per `SendEthTx` / `SendEthTxBatch` (`relayer/transaction/ethereum.go`) | Label or `multicall labels=...`, `gasUsed`, `submit`, `wait`, `total`, `tx` |
| `[bench] eth inner[i]` | Per inner call of a multicall | `label`, `gas` from the `callTracer` of `debug_traceTransaction` |
| `[bench] cosmos batch` | Per confirmed Cosmos transaction (`relayer/transaction/cosmos.go`) | `msgs`, `gasWanted`, `gasUsed`, `broadcast`, `height`, `hash` |
| `[bench] cosmos batch` | Per `SendCosmosTxBatch` call, which can split into several transactions | `msgs`, `total` |

The `[prover]` lines do not depend on benchmark mode. The relayer logs
`[prover] connected addr=<host:port> bucket=<N> vk_digest=<first 8 bytes>` for
each bucket when it connects to the prover, and a warning when it has to
resubmit a proof. The prover's own lines (`proof_id`, `bucket` and `witness`
when a job is queued, `done in <duration>` when it finishes) are in the
`proverd` log.

### Gas per inner call

`SendEthTxBatch` packs N inner calls into one transaction, and the receipt
reports only the total gas. After the transaction confirms, the relayer calls
`debug_traceTransaction` with the `callTracer`, descends past the UUPS proxy and
implementation frames, and logs one `inner[i]` line per direct child of the
multicall body:

```
[bench] eth multicall labels=updateApplicationState,recvPacket:1 gasUsed=<total> ...
[bench] eth inner[0] updateApplicationState gas=<n> (from trace)
[bench] eth inner[1] recvPacket:1 gas=<n> (from trace)
```

`gas=... (from trace)` is the gas that inner call used on-chain, as reported by
the trace.

The trace needs an RPC endpoint that exposes the `debug_` namespace
(`--http.api=...,debug` on geth). To check:

```bash
curl -X POST <rpc> -d '{"jsonrpc":"2.0","method":"rpc_modules","params":[],"id":1}'
# look for "debug": "1.0" in the response
```

If the namespace is not available, the relayer logs one `warn` line and
continues. The rest of the benchmark output is not affected.

Tests can force the mode with `utils.SetBenchEnabled(true|false)`, without
touching the environment. The definitions are in `relayer/utils/bench.go`.
