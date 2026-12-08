# Production deployment

`ProductionDeploy.s.sol` bootstraps the IBC proxies under an `AccessManager` and
removes the bootstrap account before returning the deployment addresses.
`ProductionVerify.s.sol` must be run against the same addresses and environment
configuration after deployment.

## Table of contents

- [Running the scripts](#running-the-scripts)
- [Governance requirements](#governance-requirements)
  - [Cancelling a scheduled upgrade](#cancelling-a-scheduled-upgrade)
- [Escrow launch gate](#escrow-launch-gate)
- [Light-client provisioning](#light-client-provisioning)
  - [Pinning the trust root](#pinning-the-trust-root)
  - [Governed client migration](#governed-client-migration)
  - [Migrating the Ethereum 08-wasm client on Cosmos](#migrating-the-ethereum-08-wasm-client-on-cosmos)
- [Relayer operators](#relayer-operators)
- [Relayer port allowlist](#relayer-port-allowlist)
- [Pausing](#pausing)
- [Escrow upgrade compatibility](#escrow-upgrade-compatibility)
  - [Migrating existing `RefImplIBCERC20` proxies](#migrating-existing-refimplibcerc20-proxies)
- [Upgrading a deployment that predates the AccessManager](#upgrading-a-deployment-that-predates-the-accessmanager)

## Running the scripts

Both scripts are Foundry scripts and read their configuration from environment variables.

```bash
forge script scripts/ProductionDeploy.s.sol:ProductionDeploy --rpc-url <rpc> --broadcast
forge script scripts/ProductionVerify.s.sol:ProductionVerify --rpc-url <rpc>
```

Forge plans each transaction's gas with the rules of the fork set in `foundry.toml`, so that fork must be
the one the target chain runs. The default, `osaka`, is mainnet's fork. Sepolia runs Amsterdam, which
charges several times more gas to create a contract: run both commands there with
`FOUNDRY_EVM_VERSION=amsterdam FOUNDRY_EXPERIMENTAL=true` (solc accepts `amsterdam` only in experimental
mode). The compiled code is the same under both forks; only its metadata differs.

The target chain must have the EIP-2537 precompiles: `SignatureVerifier` and the bucket verifiers
check Groth16 proofs over BLS12-381 with them. Run the two `cast call` checks of
[Chains that can verify a proof](../../README.md#chains-that-can-verify-a-proof) against `<rpc>` before
`ProductionDeploy`. Without the precompiles the deployment of `SignatureVerifier` reverts with
`MissingBLS12Precompiles()`, but only when it is broadcast: a run without `--broadcast` reports
success, and by then the `AccessManager` before it is already deployed.

| Script | Variables it reads |
|---|---|
| Both | `GOVERNANCE_ADMIN`, `BOOTSTRAP_ACCOUNT`, `RELAYER_ACCOUNT`, `PAUSER_1`, `PAUSER_2`, `UNPAUSER_ACCOUNT`, `UPGRADER_ACCOUNT`, `RATE_LIMITER_ACCOUNT`, `MISBEHAVIOUR_WATCHER`, `SECURITY_DELAY`, `PRODUCTION_ESCROW_CONFIG`, `VERIFIER_N4` to `VERIFIER_N128`, and the optional `UPGRADE_GUARDIAN_ACCOUNT` and `RELAYER_ACCOUNT_2` |
| `ProductionVerify` only | `ACCESS_MANAGER`, `ICS26_ROUTER`, `ICS20_TRANSFER`, `SIGNATURE_VERIFIER` (the addresses the deployment returned), and the optional `PRODUCTION_LIGHT_CLIENTS` |

The scripts are the reference for each variable's format and for which ones are optional; this
runbook explains the ones that carry a safety decision.

## Governance requirements

`GOVERNANCE_ADMIN` must be an OpenZeppelin `TimelockController`, or a compatible
contract exposing `getMinDelay()`, with a minimum delay at least equal to
`SECURITY_DELAY` (two days by default). The AccessManager `ADMIN_ROLE` has an
execution delay of zero by design, so the governance timelock is what protects
role and selector changes made by the administrator.

The `UPGRADER_ACCOUNT`, `UNPAUSER_ACCOUNT`, and `ID_CUSTOMIZER_ROLE` use the
AccessManager delay. The relayers, pausers, misbehaviour watcher and upgrade
guardian are immediate operational roles.

### Cancelling a scheduled upgrade

`UPGRADER_ROLE` covers `upgradeToAndCall` on the router and on ICS20Transfer,
`upgradeEscrowTo`, `upgradeIBCERC20To` and `SignatureVerifier.setBucket`. The
upgrader schedules each call in the AccessManager, and the call can execute only
once `SECURITY_DELAY` has passed. The delay is useful only if someone can stop
the call while it waits. Governance could, as `ADMIN_ROLE`, but it acts through
its own timelock, which is at least as long: a cancel it schedules becomes
executable only after the upgrade does.

`UPGRADE_GUARDIAN_ACCOUNT` is optional. When it is set, `ProductionDeploy` makes
`UPGRADE_GUARDIAN_ROLE` (role id 10) the guardian of `UPGRADER_ROLE` and grants
it to that account with no delay. The guardian can cancel a scheduled
`UPGRADER_ROLE` call at once, but it cannot schedule or execute one, so a
compromised guardian can hold an upgrade back but never push one through.
The guardian may be one of the two pausers, and must differ from every other
account: as the unpauser, one key could reopen a bridge paused for an exploit
and cancel the upgrade that fixes it. Governance stays the admin of both roles
and can replace the guardian. When it is empty, there is no guardian: only
governance can cancel, through its timelock. `ProductionVerify` checks the deployment against the variable: set,
the guardian assignment and the grant; empty, that `ADMIN_ROLE` is still the
guardian.

The guardian helps only if someone watches what is scheduled. Every scheduled
call emits `OperationScheduled` from the AccessManager:

```bash
cast logs --rpc-url <rpc> --address <access manager> --from-block <deployment block> \
  'OperationScheduled(bytes32 indexed operationId, uint32 indexed nonce, uint48 schedule, address caller, address target, bytes data)'
```

Compare each one with the changes governance approved. To cancel one that is not
on the list, send its `caller`, `target` and `data` from the guardian account
(without a guardian, governance sends the same call through its timelock):

```bash
cast send --rpc-url <rpc> <access manager> 'cancel(address,address,bytes)' <caller> <target> <data>
```

The upgrader can schedule the same call again at once, so keep watching and
cancelling until governance has revoked its `UPGRADER_ROLE`.

To add a guardian to a running deployment, governance makes two AccessManager
calls through its timelock: `setRoleGuardian(9, 10)` (`UPGRADER_ROLE`,
`UPGRADE_GUARDIAN_ROLE`) and `grantRole(10, <guardian>, 0)`. From then on, set
`UPGRADE_GUARDIAN_ACCOUNT` to that account when running `ProductionVerify`.

## Escrow launch gate

`RATE_LIMITER_ROLE` is global: it can configure every escrow, including an
escrow created after deployment. Production deployment enables a permanent
launch gate and, for each configured client, creates its escrow, installs
non-zero limits for each configured ERC-20, then activates the escrow. Both
deployment and verification reject zero-address or non-contract token entries.

Every id in `PRODUCTION_ESCROW_CONFIG` must be a **custom** client id, not one
in the `client-` namespace (or `channel-`). The escrow is created and activated
before any client exists, and the default-ID `addClient` is permissionless, so
the first caller could take a launch id such as `client-0` and inherit its
activated escrow. Custom ids are disjoint from that namespace and can only be
registered by the `ID_CUSTOMIZER_ROLE` holder. Deployment and verification
reject any other id.

For a later client, preserve the same order: `createEscrow(clientId)` through
governance, install non-zero limits from the rate-limiter account, then call
`activateEscrow(clientId, tokens)` through governance. Packet processing
rejects a missing or inactive escrow, so the client cannot operate before its
listed tokens have the configured limits.

Activation is a point-in-time check of only the supplied token list. Removing a
limit later by setting it to `0` does not deactivate the escrow, and tokens not
included in the activation call remain uncapped. Governance and the rate-limiter
must therefore treat later token additions and limit changes as separate safety
decisions.

A limit caps what the escrow pays out on proofs from the counterparty: receives,
and refunds on an error acknowledgement or a timeout. Outgoing transfers free none
of it. The full limit can leave at once and usage then decays at the limit per
24 hours, so **up to twice the limit can leave within any 24 hours**. Set each
limit to at most half of what may leave in a day, and above the honest daily peak
of receives plus refunds. A transfer above its limit is refused, because its
refund could never pass. A refund the limit refuses reverts its acknowledgement or
timeout: the packet stays pending, and the relayer logs it as a dropped
acknowledgement or timeout and retries it with backoff (10 minutes, doubling to
6 hours) until usage has decayed. Lowering a limit below the amount of a packet in
flight holds that packet's refund until the limit is raised again.

When upgrading an existing live deployment, activate every existing escrow with
its required token list **before** calling `enableEscrowLaunchGate()`. The active
mapping defaults to `false`, so enabling the permanent gate first would halt
packet processing for those clients. `activateEscrow` is available before the
gate is enabled, which permits this safe migration order.

## Light-client provisioning

The documented `./relayer create-clients-eth` flow submits `addClient` directly
from the relayer key. A production deployment grants the custom-ID overload,
`addClient(string clientId, CounterpartyInfo, address client)`, to governance
with an AccessManager delay, so that command is not a complete production
provisioning flow. The default-ID overload, `addClient(CounterpartyInfo,
address)`, is **not** access-controlled in any deployment: anyone can call it
and receive the next `client-<seq>` id. Do not rely on `client-N` ids for
anything that must be operator-controlled, and register launch clients under
their custom id. Deploy the light-client implementation separately, then
schedule and execute the custom-ID `addClient` calldata through the governance
and AccessManager timelocks before writing the resulting client address to
relayer configuration.

A `SpectreClient` is built with its UpdateClient, Membership and Misbehaviour
modules as immutables, and its constructor reverts with
`ModuleHasNoCode(module)` for an address that holds no code, `address(0)`
included, so deploy the three modules first. `./relayer create-clients-eth`
applies the same rule before it spends gas: it refuses to deploy unless
`update_client`, `membership` and `misbehaviour` are set and hold code on
`eth_rpc_url`.

A client deployed before this check, with a misbehaviour module that has no
code, treats a call to that module as a verified proof. Whoever may submit
misbehaviour (anyone, when the client was deployed with
`roleManager == address(0)`) can then freeze it with two identical headers and
a quorum in the proof metadata. The module addresses are private immutables
with no getter, so they have to be read from the constructor arguments. For a
client created by a plain contract-creation transaction, which is what
`./relayer create-clients-eth` sends, the ABI-encoded arguments follow the
creation code in that transaction's input data, and their first three 32-byte
words are the UpdateClient, Membership and Misbehaviour module addresses, in
that order. A client created through a factory or with `CREATE2` has no such
transaction: its arguments are in the factory call's input or in the internal
call trace of the transaction that created it. Migrate any client whose
misbehaviour module has no code (see [Governed client migration](#governed-client-migration)).

`addClient` (both overloads) rejects a light-client address that holds no code
and a counterparty whose Merkle prefix has no elements, so the scheduled
custom-ID call reverts at execution if the light client has not been deployed
by then. A prefix with a single empty element is valid; an empty list is not.

The router does not deduplicate clients. Two local clients that name the same
counterparty client id share that counterparty's receipt and acknowledgement
paths (`ICS24Host.packetReceiptCommitmentPathCalldata` and
`packetAcknowledgementCommitmentPathCalldata`). A packet sent through an
unofficial duplicate can therefore be acknowledged with the official packet's
acknowledgement when their sequences coincide, and it can never time out. Only
funds a user chose to send through the duplicate are affected, but the
default-ID overload is permissionless, so anyone can create one. Wallets,
front ends and relayer configurations must use the launch ids listed in
`PRODUCTION_ESCROW_CONFIG`, never a `client-N` id they have not checked against
`getClient` and `getCounterparty`.

Once the launch clients are registered, re-run `ProductionVerify.s.sol` with
`PRODUCTION_LIGHT_CLIENTS`: one entry per id in `PRODUCTION_ESCROW_CONFIG`
`.clients`, in the same order, each holding the client's address and the trust
root it was created from (see [Pinning the trust root](#pinning-the-trust-root)):

```json
{"lightClients":[{"address":"0x…","chainId":"cosmoshub-4","trustedHeight":1234,
  "consensusStateHash":"0x…","trustingPeriod":1209600,"unbondingPeriod":1814400}]}
```

Verification then requires `getClient(<launch id>)` to return exactly that
address, so a launch id registered to any other contract fails. It also reads
the client: its chain id and both periods must match, it must not be frozen, and
`getConsensusStateHash(trustedHeight)` must equal `consensusStateHash`. That hash
covers the trusted header's app hash, time and next validators hash, which the
client's first pinned validator set is bound to, so a client created from any
other block fails. Consensus states are never deleted, so the check still holds
after the relayer has updated the client. The variable is optional because the
clients do not exist when the bootstrap is first verified; when it is unset the
script logs that registration was not verified and passes, so a pass without it
says nothing about the launch clients.

### Pinning the trust root

A `SpectreClient` trusts the validator set of the block it is created from for
as long as it lives. Every later update is proven against that set, and
misbehaviour is judged against it too, so a client created from a fake chain can
never be frozen by the real one. Check that block before the client exists.

`./relayer create-clients-eth` and `./relayer genesis` take the same flags:

| Flag | Effect |
|---|---|
| `--trusted-block H` | Trust the block at height `H`, which every witness that answers must hold. Default: the latest height that the RPC and every answering witness can serve. |
| `--trusted-hash 0x…` | Optional. Refuse unless the header at `H` has this hash. Needs `--trusted-block`. |
| `--unbonding-period S` | Refuse unless the chain's staking unbonding period is `S` seconds. The hash does not cover it. |
| `--witness-rpc URL` | Repeatable. Refuse if this RPC reports another header hash or unbonding period. An RPC that is down is skipped with a warning. |

The relayer also checks that the header is the one it asked for and that more
than 2/3 of its own validator set signed it. A check that fails stops the command
before any transaction is sent. A witness that disagrees stops it as well: there
is no majority vote, because agreement means something only when the sources are
independent, which the relayer cannot check. A witness that is down is skipped
with a warning, so the command still runs when only the RPC in `config.json`
answers. A witness that answers but cannot serve the trusted block stops the
command, even for a height given with `--trusted-block`: that height may have
been read off the RPC in `config.json`. Without `--trusted-block`, a witness more
than 100 blocks behind that RPC also stops the command. When neither
`--trusted-hash` nor a witness confirms the block, as on a devnet without these
flags, the command logs that the trust root was not cross-checked; when only
`--trusted-hash` does and `--unbonding-period` is not given, that the unbonding
period was not.

For a production client:

1. Choose a recent height `H` that every witness holds, a few blocks below
   their latest block. Optionally, get its block hash and the staking
   unbonding period from a source that does not depend on the RPC in
   `config.json`, such as a validator operator.
2. Run `./relayer create-clients-eth` with `--trusted-block` and one
   `--witness-rpc` for each RPC in your list of trusted RPCs, plus
   `--trusted-hash` and `--unbonding-period` if step 1 gave them. It logs the
   trust root it used (`[CreateCosmosClient] trust root:` and the `clientState:`
   line). A `skipped witness` warning means that RPC confirmed nothing. On a
   production deployment it then stops at `addClient`, which only governance
   may call: register the address from its `SpectreClient deployed at` line as
   in [Light-client provisioning](#light-client-provisioning).
3. Have someone else compute the same values on their own node:
   `TENDERMINT_RPC_URL=<their node> ./relayer genesis --trusted-block H`,
   with the same `--trusting-period` if one was given. The `ChainID`, `Height`,
   `BlockHash`, `ConsensusStateHash` and both periods of the `TrustRoot` it
   prints must equal what step 2 logged; its other fields say how each run was
   checked.
4. Record those values with the launch and pass them to `ProductionVerify` as
   `PRODUCTION_LIGHT_CLIENTS`: `chainId` is `ChainID`, `trustedHeight` is
   `Height`, `consensusStateHash` is `ConsensusStateHash`, and the two periods
   are `TrustingPeriod` and `UnbondingPeriod`.

#### The Ethereum client on Cosmos

`./relayer create-clients-cosmos` builds the Ethereum client from one beacon
API: the genesis, the fork schedule, a finalized checkpoint with its sync
committee, and the next sync committee from a light client update. The client
stores both committees as given and trusts what they sign, so the command first
checks that the bootstrap belongs to the checkpoint block and that at least two
thirds of its committee signed the update that names the next one. A check that
fails stops it before `MsgCreateClient` is sent. `--witness-beacon URL`
(repeatable) refuses if a witness reports another genesis, fork
schedule, block root at the checkpoint slot, checkpoint header (with the
execution block's hash, state root, timestamp and number), or current or next
sync committee. A witness that disagrees stops the command before
`MsgCreateClient` is sent, and one that does not serve its genesis or spec is
skipped with a warning. The checkpoint is not the witness's choice, so a
witness that cannot serve its block root, bootstrap or light client update stops
the command too. When no witness confirms the trust root, the command
logs that it was not cross-checked.

`--trusted-block-root 0x…` pins the checkpoint: the client is created from that
block or not at all, and the beacon node in the config must hold it as
finalized. Take the root of a recent finalized checkpoint from a source that does
not depend on that beacon node, such as your own beacon node (`data.finalized.root`
of `/eth/v1/beacon/states/finalized/finality_checkpoints`). A beacon node serves
no bootstrap for a checkpoint whose first slot has no block; take a later one
then. The pin does not cover the fork schedule or the slot timing, so also pass
the beacon nodes of your list of trusted endpoints as `--witness-beacon`.

#### The client creator on Cosmos

ibc-go makes the key that sends `MsgCreateClient` the client creator. Until it is
deleted, that key can change the client's `allowed_relayers` and so refuse every
other relayer's update; after that, only governance can. On ibc-go v10.0,
registering the counterparty deletes the creator and `allowed_relayers` does not
exist; the list below is for v10.1 or later.

- `create-clients-cosmos` deletes it in the transaction that registers the
  counterparty.
- An L2 client created without `counterparty_client_id` keeps it. With the same key:
  `tx ibc client add-counterparty`, then `tx ibc client delete-client-creator <client-id>`.
- A client created by an older relayer keeps it too: delete it the same way.
- Before launch: `query ibc client creator <client-id>` prints an empty creator for
  every client.

### Governed client migration

Migration is scoped by `LIGHT_CLIENT_MIGRATOR_ROLE_<clientId>`. No deployment
script grants it: the bootstrap cannot grant it for a `client-N` id, which does
not exist yet. For a custom launch id the role id is derived from the id alone,
so `getLightClientMigratorRole(clientId)` already answers and the grant can be
made before the client is registered.

A frozen client rejects `verifyMembership` and `verifyNonMembership`
(`SpectreClient.sol`, `notFrozen`), so acknowledgements and timeouts, and with
them every refund of an escrowed transfer, stop until the client is unfrozen
(a governance action, see [MISBEHAVIOUR.md](MISBEHAVIOUR.md#7-recovery)) or replaced by a migration.
Without a migrator in place, a migration also has to wait for the role grant to
clear the governance delay before its own wait of at least 48 hours can start.
Grant the role, with a non-zero delay, for every launch client **before** its
escrow is activated, so that recovering from a freeze costs only the proposal
wait.

1. Read the role ID from `getLightClientMigratorRole(clientId)`.
2. Through governance, grant that role to the approved migrator with a
   **non-zero** AccessManager execution delay. A zero-delay grant cannot create a
   proposal.
3. The granted migrator calls `proposeClientMigration` directly with the exact
   client ID, counterparty information, and replacement light-client address.
4. Verify the emitted proposal or `getClientMigration(clientId)`, then wait
   until `executeAfter`.
5. During the execution window, any account may submit the exact committed
   values to `executeClientMigration`.
6. Revoke the per-client role after the approved migration is complete.

The contract enforces a wait of `max(role execution delay, 48 hours)` and
re-checks at execution that the original proposer still holds the role, and
still with a non-zero execution delay. The proposal must preserve the client's
existing counterparty client ID and Merkle prefix; changing either binding is
rejected before the delay begins. Both `proposeClientMigration` and
`executeClientMigration` reject a replacement client address that holds no code,
so a migration can neither unregister a client nor leave it unable to verify.

`migrateClient` remains an ABI-compatible alias for
`executeClientMigration`; it executes a mature matching proposal rather than
failing unconditionally. New operator tooling should use the explicit
`executeClientMigration` name.

Cancellation requires `PAUSER_ROLE` with AccessManager execution delay
**exactly zero**. Such a pauser may call `cancelClientMigration` even while the
router target is closed.

`executeClientMigration` is not gated by the router's pause. It checks only that
the router target is not closed in the AccessManager, so a mature proposal can
still be executed by anyone while the router is paused. During an incident the
control is `cancelClientMigration`, together with revoking the migrator role.

An authorized migrator can occupy a client ID with an unwanted proposal for the
full proposal window. Revoking that migrator blocks execution, but does not free
the proposal slot until it expires. For an unwanted proposal, revoke the role
and have a zero-delay pauser cancel it before granting a replacement migrator.

### Migrating the Ethereum 08-wasm client on Cosmos

The Ethereum client that Cosmos runs (`programs/cw-ics08-wasm-eth`, an ICS-08 wasm
client) is not covered by the router procedure above. It is migrated by a
governance `MsgMigrateContract` whose `migration` is `code_only`, `reinstantiate`
or `update_fork_parameters`. Every migration needs a wasm checksum the client does
not already run, because ibc-go refuses a migration to the current checksum
(`ErrWasmCodeExists`, `modules/light-clients/08-wasm/v10@v10.3.0/keeper/keeper.go:154-156`).

- `code_only` swaps the code and writes no client or consensus state.
- `update_fork_parameters` replaces the fork schedule. The genesis parameters and
  any fork the client has already reached (its epoch is at or before the epoch of
  the client's latest slot) cannot change, because the fork version selects the
  signing domain. A fork that has not activated can be scheduled or moved, but only
  to an epoch after the client's latest one, and activation epochs must not
  decrease from Altair to Gloas. A client created with a wrong version for an
  active fork is repaired with `reinstantiate`, not with this variant.
- `reinstantiate` is the only way to unfreeze the client, or to bring back one
  that has expired. It deletes **every**
  stored consensus state, then writes the new client state and its bootstrap
  consensus state. Nothing else removes a consensus state, so before this the set
  only grows. Membership proofs verify against stored consensus states only: a
  proof built at a height older than the bootstrap stops verifying, and packets in
  flight must be proven again at the bootstrap height or later. The work grows with
  the number of stored consensus states, so check that it fits the proposal's gas
  limit before relying on it for a recovery.

`reinstantiate` rejects a bootstrap whose client state is already frozen, has
`sync_committee_size` of zero, has `min_sync_committee_participants` outside
`1..=sync_committee_size`, or has fork epochs that decrease. It also rejects a
consensus state without `next_sync_committee`, because a client that does not know
its next committee cannot cross into the next sync-committee period.
`create-clients-cosmos` always sets it; a hand-written bootstrap must too.

The client expires when it is left without an update for too long. A consensus
state knows the sync committee of its own period and of the next one, and
verifies updates only while one of those two is on duty. Once the Cosmos block
time is in the period after them, the client reports `Expired`, ibc-go refuses
its updates and packet messages, and only `reinstantiate` brings it back. On
mainnet a period is 8192 slots of 12 seconds, about 27 hours, so a client lasts
between 27 and 55 hours after its latest update, depending on where in its
period that update landed. A running relayer refreshes the client well inside
that window; two operators keep it alive when one of them stops.

## Relayer operators

Only `RELAYER_ROLE` (role id 1) can call the router's `recvPacket`, `ackPacket`,
`timeoutPacket`, `updateApplicationState` and `updateConsensusState`. A sender
cannot finish its own refund on Ethereum: while no relayer runs, the
acknowledgement or timeout of a packet sent from Ethereum waits, and its tokens
stay in escrow until a relayer runs again. Run two relayers, from two operators,
so that one operator stopping does not stop refunds.

- **Trust:** every call `RELAYER_ROLE` opens still needs a valid proof, but the
  role is also a defense layer: an attack through a broken light client needs a
  relayer key as well. Each key granted is one more to protect, and revoking one
  waits for the governance timelock. Grant it only to an operator you would trust
  with the first key.
- **At deployment:** set `RELAYER_ACCOUNT_2` to the second operator's Ethereum
  key. `ProductionDeploy` grants it `RELAYER_ROLE` with no delay and refuses a key
  equal to any other account, `RELAYER_ACCOUNT` included. `ProductionVerify`
  checks the grant when the variable is set.
- **After deployment:** governance calls `grantRole(1, <address>, 0)` on the
  AccessManager through its timelock, so it takes at least `SECURITY_DELAY`:
  grant the key before it is needed. `revokeRole(1, <address>)` removes an
  operator the same way. From then on, set `RELAYER_ACCOUNT_2` to that key when
  running `ProductionVerify`. The AccessManager does not list role members; its
  `RoleGranted` and `RoleRevoked` events do:

  ```bash
  cast logs --rpc-url <rpc> --address <access manager> --from-block <deployment block> \
    'RoleGranted(uint64 indexed roleId, address indexed account, uint32 delay, uint48 since, bool newMember)' 1
  cast logs --rpc-url <rpc> --address <access manager> --from-block <deployment block> \
    'RoleRevoked(uint64 indexed roleId, address indexed account)' 1
  ```

- **Joining the path:** the second operator starts from a copy of the first
  operator's `config.json` (contract addresses, client ids), points its endpoints
  at its own nodes, and loads its own keys from its own env file. It never runs
  `create-clients-cosmos` or `create-clients-eth`: those create new clients.
  Leave `ROLE_MANAGER` unset: it defaults to the router, so client updates go
  through the router and `RELAYER_ROLE` is all the key needs. That holds for a
  client created with the router as its role manager, the default of
  `create-clients-eth`.
- **Nothing shared:** each operator runs its own host, Ethereum key, Cosmos key,
  RPC endpoints and prover (`PROVER_ADDR`). Each prover must serve the proving
  keys of the deployed `Groth16Verifier_N{N}`, or every client update fails: set
  `PROVER_VK_SHA256` and the relayer refuses any other prover. Two hosts on one
  key hand out the same nonce or account sequence, and the relayer's signer locks
  see only their own machine.
- **Cosmos `allowed_relayers`:** empty by default, which lets any account relay.
  When it is set, ibc-go refuses `MsgUpdateClient`, `MsgRecvPacket`,
  `MsgAcknowledgement` and `MsgTimeout` from every other signer, so list both
  operators' Cosmos addresses. The client creator (the key that ran
  `create-clients-cosmos`) and governance can change the list
  (`MsgUpdateClientConfig`).
- **Both running at once:** the relayers do not coordinate, so both may submit
  the same packet. It still lands once: the router answers a repeated
  `recvPacket`, `ackPacket` or `timeoutPacket` with `Noop`. The repeated
  transaction is still mined and paid for, with the client update it carries, so
  fund both Ethereum keys for it. When both update a client at once, an update
  overtaken by the other relayer's is not applied, on either chain: that relayer
  logs a warning, rebuilds against the client's new height and carries on.

## Relayer port allowlist

The relayer handles only the packets of the IBC apps whose ports are listed in
`allowed_ports` in its config (default `["transfer"]`); see
[`allowed_ports`](E2E_LOCAL.md#allowed_ports-which-apps-the-relayer-pays-for) for the
rules. A port name identifies an app only on its own chain, and the list applies to
both: add a port only after the app you mean to pay for is registered under that name
on each chain. On the router, only `ID_CUSTOMIZER_ROLE` can register a named port
(`addIBCApp(string, address)`).

## Pausing

The router and ICS20Transfer have separate pause switches and they do not stop
the same things.

Pausing the router stops `sendPacket` and `recvPacket` (`ICS26Router.sol`,
`whenNotPaused`). `ackPacket` and `timeoutPacket` stay open, so refunds of
packets that were already sent are still processed. A relayed `recvPacket`
reverts as a whole before any receipt is written, so the packet is not consumed
and can still be delivered after the router is unpaused. The relayer holds such
receives while the router reads paused (`relayer status` shows `HELD`) and relays
them after the unpause; one whose timeout passes first is refunded on its source chain.

Pausing ICS20Transfer alone stops `sendTransfer`, `sendTransferWithPermit2`,
`sendTransferWithSender` and `onRecvPacket`, but not acknowledgements and
timeouts (`ICS20Transfer.sol`). The router does not know about it: it still
accepts `recvPacket`, writes the receipt, calls the paused application and
commits the resulting `EnforcedPause()` failure as an error acknowledgement.
Every inbound packet relayed in that window is refunded on its source chain and
**can never be delivered**, not even after ICS20Transfer is unpaused.

Pause and unpause in this order, so that the router is never open while
ICS20Transfer is closed:

1. Pause the router.
2. Pause ICS20Transfer, if it has to be paused as well.
3. Unpause ICS20Transfer.
4. Unpause the router last.

## Escrow upgrade compatibility

**Rule: upgrade the Escrow beacon, the IBCERC20 beacon and ICS20Transfer atomically.
If that is not possible, upgrade the Escrow beacon first, then the IBCERC20 beacon and
ICS20Transfer atomically with each other.** The rest of this section gives the reasons.

The token-layer correctness upgrade changes the `Escrow.recvCallback` and
`Escrow.sendRefund` ABI, but ICS20Transfer no longer calls either: receives and
refunds both go through `Escrow.send`, which every escrow implementation has.

From this ICS20Transfer implementation on, outgoing transfers free no escrow
rate-limit capacity and refunds count toward the limit (see
[Escrow launch gate](#escrow-launch-gate)). A credit an earlier implementation
recorded at send is deleted when its packet settles, and the refund is charged in
full. A packet in flight at the upgrade that carries more than its limit is
refunded only once the limit is raised.

The order comes from the burn-signature change. `Escrow` gains
`burn(IMintableAndBurnable,uint256)` and
ICS20Transfer starts calling it instead of burning through the token directly,
so the Escrow beacon must be upgraded before, or atomically with, the
ICS20Transfer implementation. A new transfer implementation against an old
escrow reverts on any send that returns a voucher to its source chain, because the
function it calls does not exist there.

The token side changes too: `IMintableAndBurnable.burn` becomes `burn(uint256)`,
burning the caller's own balance and restricted to the escrow, replacing
`burn(address,uint256)`.

The two ends of the burn therefore have to flip together. Working through the
combinations, an old ICS20Transfer burns through the token directly and needs
the old `burn(address,uint256)`; a new one burns through the escrow and needs
the new `burn(uint256)`. Upgrading the IBCERC20 beacon first breaks the old
transfer implementation for the same reason upgrading ICS20Transfer first
breaks against the old escrow.

The Escrow beacon is the exception: its new `burn` is unreachable until
ICS20Transfer calls it, so it can be upgraded on its own at any point
beforehand.

So either upgrade all three atomically, which is the recommended path, or upgrade the
Escrow beacon first and then the IBCERC20 beacon **and** ICS20Transfer
atomically with each other. No send returning a voucher to its source chain may
be relayed while those two are out of step.

Any custom ERC20 registered through `setCustomERC20` must also implement the
new `burn(uint256)` and restrict it to its escrow. A token still exposing
`burn(address,uint256)` will revert once ICS20Transfer routes the burn through
the escrow. `mint(address,uint256)` is unchanged.

### Migrating existing `RefImplIBCERC20` proxies

The updated `RefImplIBCERC20` (the reference custom ERC20 in `test/utils/`) appends its escrow address to the existing
ERC-7201 storage namespace. Proxies initialized by the older reference
implementation have only the preserved `_ics20` field, so their owner must
migrate the new escrow field atomically with the implementation upgrade:

```solidity
proxy.upgradeToAndCall(
    address(newRefImplIBCERC20),
    abi.encodeCall(RefImplIBCERC20.initializeEscrow, (escrowAddress))
);
```

`escrowAddress` must be non-zero. `initializeEscrow` is an owner-only
`reinitializer(2)` and additionally rejects a proxy whose escrow is already
configured, so it cannot replace an escrow or run twice. Perform this call
before allowing return-to-source voucher sends; those sends route the burn
through the configured escrow.

## Upgrading a deployment that predates the AccessManager

Each of these contracts has a one-time `initializeV2` that installs the
AccessManager as its authority. Run them in this order:

1. `ICS20Transfer.initializeV2(authority)`. It authenticates the caller through
   the router's legacy `isAdmin`, which a router running the current
   implementation no longer exposes (`ICS20Transfer.sol`, `initializeV2`), so
   ICS20Transfer has to be initialized while the router is still on the legacy
   implementation.
2. `ICS26Router.initializeV2(authority)`. It requires a legacy administrator
   and clears the legacy administrators.
3. `Escrow.initializeV2()` on every escrow. Anyone can call it, and it copies
   the authority from ICS20Transfer, so it has to follow step 1. Called earlier
   it reverts with `AccessManagedInvalidAuthority(address(0))`: an escrow
   initialized without an authority would keep none, and its rate limit could
   never be set.
