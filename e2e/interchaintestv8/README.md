# End-to-end testing suite (interchaintest)

The e2e tests are built on the [interchaintest](https://github.com/cosmos/interchaintest)
library. Each run boots a real Ethereum PoS devnet (Kurtosis + ethereum-package),
a real IBC-Go simd chain (Docker), starts the Spectre relayer binary against
them, then drives ICS-20 packet flows end-to-end.

Each test boots a full devnet from scratch and is slow; `just test-e2e` allows up to
120 minutes per invocation (`-timeout 120m` in the `justfile`). The suite runs in CI
and locally.

Spectre's relayer is an **event-driven daemon**. Tests therefore *wait* for the
daemon to drive each step, with `require.Eventually` polling the end state after
the relay. They do not build or broadcast relay transactions themselves.

## Prerequisites

On top of the toolchain in the [repo root README](../../README.md#requirements):

- **Docker** daemon running
- **[Kurtosis CLI](https://docs.kurtosis.com/install/)** installed
- A spectre-prover checkout (`PROVER_REPO`, default `../prover`) and access to the private
  gnark forks it builds from (`GOPRIVATE`), per [Prover service](../../README.md#prover-service)

The suite only exercises bucket 4 (single-validator simd chain), which is what the
prover's `-buckets` flag builds by default. The full bucket family takes far longer
to build and is not needed here.

`just test-e2e` first runs these recipes:

- `clean-foundry` — wipes `cache/`, `out/`, `broadcast/`
- `install-go-relayer` — `go build -o $GOPATH/bin/relayer ./cmd`
- `build-prover-artifacts` — `scripts/solidity/build-prover-artifacts.sh`
  (runs the spectre-prover checkout's setup tool; generates the configured buckets, N=4 by
  default, as `$PROVER_REPO/bin/n{N}/{r1cs,pk,vk}.bin` and
  `contracts/verifiers/Groth16Verifier_N{N}.sol`)

When every configured artifact already exists the script exits without regenerating
anything, so later runs reuse them. `scripts/solidity/build-prover-artifacts.sh --force`
rebuilds on purpose, which changes the verifying key (see
[Regenerating prover artifacts](../../README.md#regenerating-prover-artifacts)).

## Run a test

From the repo root:

```bash
# Single test by full name (SUITE/CASE)
just test-e2e TestWithEthCosmosTestSuite/Test_ICS20TransferERC20TokenfromEthereumToCosmosAndBack

# Shortcut by suite (drops the TestWith...Suite/ prefix)
just test-e2e-eth-cosmos Test_Deploy
just test-e2e-relayer Test_5_RecvPacketToEth
just test-e2e-multichain Test_Deploy
```

The recipe sets `ETH_TESTNET_TYPE=pos` and `RELAYER_BINARY=$GOPATH/bin/relayer`, and
runs the test inside `scripts/local/run_prover.sh --`, which builds and starts `proverd`
from the spectre-prover checkout (`PROVER_REPO`, default `../prover`) and sets
`PROVER_ADDR` for the relayer. Running a test outside the recipe needs a `proverd` you
started yourself and `PROVER_ADDR` pointing at it.

## `EthCosmosTestSuite` daemon cases

| Test | What it verifies |
|------|------------------|
| `Test_Deploy` | contracts deployed, wasm-eth client + Spectre + AddClient + counterparty register all wired |
| `Test_ICS20TransferERC20TokenfromEthereumToCosmosAndBack` | full ETH→Cosmos→ETH round-trip (5 phases: recv, ack, return-send, return-recv, return-ack) |
| `Test_25_ICS20TransferERC20TokenfromEthereumToCosmosAndBack` | batched 25-packet ETH→Cosmos→ETH round-trip using auto-relay waits |
| `Test_50_ICS20TransferERC20TokenfromEthereumToCosmosAndBack` | batched 50-packet ETH→Cosmos→ETH round-trip using auto-relay waits |
| `Test_ICS20TransferERC20TokenFromEthereumToCosmosAndBackFails` | ETH→Cosmos vouchers are restored on Cosmos after a Cosmos→ETH return transfer writes an error ack |
| `Test_ICS20TransferNativeCosmosCoinsToEthereumAndBack` | full Cosmos→ETH→Cosmos round-trip for native coin |
| `Test_ICS20TransferLargeAmountFromEthereumToCosmosAndBack` | bigint round-trip (`transferAmount = 5×10²²`, half of `StartingERC20Balance`) |
| `Test_TimeoutPacketFromEth`, `Test_5_TimeoutPacketFromEth`, `Test_10_TimeoutPacketFromEth` | 1 / 5 / 10 short-deadline ETH→Cosmos packets settle by either auto-delivery or timeout refund with balanced cross-chain accounting |
| `Test_TimeoutPacketFromCosmos`, `Test_10_TimeoutPacketFromCosmos` | 1 / 10 short-deadline Cosmos→ETH packets settle by either auto-delivery or timeout refund with balanced cross-chain accounting |
| `Test_TimeoutPacketEthRemintsVouchers` | timed-out ETH→Cosmos voucher transfer remints/restores the ETH-side voucher balance |
| `Test_TimeoutPacketCosmosRemintsVouchers` | Cosmos→ETH voucher transfer with a 10 s deadline (shorter than the relay) times out; Cosmos-side voucher balance restored |
| `Test_ErrorAckToEthereum` | Cosmos transfer module writes error ack → `MsgAck` on ETH → escrow refund |

## `RelayerTestSuite` daemon cases

`TestWithRelayerTestSuite` (`relayer_test.go`) is driven by the same daemon and
waits for it instead of pulling a relay transaction. Run one case with
`just test-e2e-relayer <name>`, or dispatch the manual "E2E — Relayer" workflow.

| Test | What it verifies |
|------|------------------|
| `Test_5_RecvPacketToEth`, `Test_10_RecvPacketToEth` | 5 / 10 transfers sent on Cosmos are delivered to Ethereum by the daemon |
| `Test_5_BatchedAckPacketToEth`, `Test_10_BatchedAckPacketToEth` | 5 / 10 ERC20 transfers sent from Ethereum are delivered to Cosmos and their acks relayed back; the commitments are removed |
| `Test_10_RecvPacketToCosmos` | 10 ERC20 transfers sent from Ethereum are delivered to Cosmos by the daemon |
| `Test_10_BatchedAckPacketToCosmos` | transfers sent on Cosmos are received on Ethereum and acknowledged on Cosmos; the commitments are removed |

## `MultichainTestSuite` cases

`TestWithMultichainTestSuite` (`multichain_test.go`) runs two simd chains and one
Ethereum devnet. Run one case with `just test-e2e-multichain <name>`.

Two relayers, one per Cosmos chain, each on its own ETH key: the signer lock refuses a
second process on one key. The deployer grants the second key `RELAYER_ROLE`
(`grantRole(1, <key>, 0)`).

| Test | Route |
|------|-------|
| `Test_Deploy` | contracts and clients for both Cosmos chains are wired |
| `Test_TransferCosmosToEthToCosmosAndBack` | Cosmos A → Ethereum → Cosmos B, and back |
| `Test_TransferEthToCosmosToCosmosAndBack` | Ethereum → Cosmos A → Cosmos B, and back |
| `Test_TransferCosmosToCosmosToEth` | Cosmos A → Cosmos B → Ethereum |

## `SpectreClientTestSuite` cases

`TestWithSpectreClientTestSuite` (`spectre_client_test.go`) tests the Spectre client
on its own, without the daemon matrix: `Test_Deploy` and `Test_UpdateClient`.
Generating Solidity fixtures from `Test_UpdateClient` is not supported.

## Troubleshooting

| Symptom | Cause | Fix |
|---------|-------|-----|
| `bind: address already in use` while starting a chain | interchaintest picked a host port another process took first | rerun the test |
| Docker API `500 Internal Server Error`; Kurtosis cannot clone a package | Docker Desktop lost its VM network (`no route to host` in `com.docker.backend.log`) | restart Docker Desktop, then `kurtosis engine restart` |
| `another relayer process ... already signing EVM transactions` | two relayers on one ETH key | one ETH key per relayer, each granted `RELAYER_ROLE` |
