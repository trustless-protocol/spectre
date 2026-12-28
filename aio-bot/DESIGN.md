# aio-bot design

English copy of `DESIGN_VIE.md`. Change one file, change the other.

aio-bot is a standalone binary. It watches one Spectre relay path and posts alerts to Slack.

## Scope

- One bot watches one relayer config, i.e. one relay path. Same rule as the relayer.
- L1 only: Cosmos <-> Ethereum.
- The bot only reads chains and the relayer. It never signs or sends a transaction, and never reads a private key.

## Files

| File | Default | Content |
| --- | --- | --- |
| Relayer config | `relayer/config.json` | Same format as `relayer/config.json`. The bot never edits this file |
| Alerts config | `aio-bot/alerts.json` | What to check and how to notify (see below) |
| State | `aio-bot/state.json` | Firing alerts, last send times, event cursors, first-seen packet times |
| Env file | none | Token and channels of the apps that receive alerts (see Env file) |

- `alerts.json` is optional. Missing file or missing entry = default, i.e. everything on.
- An unknown check name in `alerts.json` is a startup error, so a typo cannot silently leave a check unconfigured.
- Default paths are relative to the working directory, as in the relayer.

## Env file

v1 has Slack only. Discord and Telegram come later, one folder per app: `app/<name>/`.

```bash
# aio-bot/.env  (git ignores *.env; the template is aio-bot/.env.example)
SLACK_OAUTH_TOKEN=xoxb-...             # Bot User OAuth Token of the Slack app
SLACK_CHANNELS=C0123ABCD,C0456EFGH     # channel IDs, comma-separated
SLACK_APP_TOKEN=xapp-...               # optional: app-level token (connections:write), to answer mentions
```

- The Slack app needs the `chat:write` scope. Invite the app to each channel (`/invite @<app name>`).
- The bot posts with `chat.postMessage`. Every channel receives every message. A message that reached at least one channel counts as sent: a channel that refused it is logged and misses it, it is not retried.
- With `SLACK_APP_TOKEN` set, the bot answers mentions over Socket Mode: it opens a WebSocket to Slack, so it needs no public URL.
  - In the Slack app: turn on Socket Mode, then subscribe to the bot event `app_mention` (scope `app_mentions:read`).
  - Commands: `help`, `status`, `alerts`, `checks`, `check <name>`. A mention with no command is `help`.
  - The bot answers in the mention's thread, and only in the channels of `SLACK_CHANNELS`.
- `notify.slack` is `true` but `SLACK_OAUTH_TOKEN` or `SLACK_CHANNELS` is missing: startup error. Alerts must not go where nobody reads them.
- Later apps use the same interface:

```go
type App interface {
    Name() string                             // "slack"; same as its key in notify
    Send(ctx context.Context, msg Message) error
}
```

## CLI

```text
aio-bot run         [flags]   # main loop
aio-bot check       [flags]   # one pass, print results, exit 1 on any WARN/CRIT or a failed check (config test)
aio-bot notify-test [flags]   # send one test message to every enabled app
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--config` | `relayer/config.json` | Relayer config |
| `--alerts` | `aio-bot/alerts.json` | Alerts config |
| `--state-file` | `aio-bot/state.json` | State |
| `--env-file` | empty | Read env from this file only when given (relayer convention) |
| `--grpc-addr` | `127.0.0.1:50070` | Bot's own gRPC query server; empty = off |

## Checks

Each check is one file in `checks/` that registers itself. The engine never names a check.

```go
type Check interface {
    Name() string                               // key in alerts.json
    Defaults() json.RawMessage                  // default params
    Init(env *chain.Env, params json.RawMessage) error // ErrSkip when a required input is missing
    Needs() []chain.Endpoint                           // endpoints it reads
    Run(ctx context.Context) []Finding
}

// Optional: Err() error reports a whole-round failure; DownEndpoints() says which endpoints are down (endpoint_down).

type Finding struct {
    Key      string   // stable id inside the check, e.g. "eth_rpc_url", "cosmos->eth/42"
    Severity Severity // OK, INFO, WARN, CRIT
    Message  string
    Once     bool     // event: sent once, never repeated, no "resolved"
}
```

Adding a check = one new file + one row in the table below. Nothing else changes.

- A check that is on but lacks an input (e.g. no wallet address) is `skipped`, not an error.
- Skipped checks are listed in the startup message, the daily summary and gRPC `Status`.
- A check that returns an error is `error` for that round. The bot keeps running.
- Event-based checks return findings with `Once = true`. The table marks them "once".

### Checks in v1

| Name | Severity | Detects | Default params |
| --- | --- | --- | --- |
| `endpoint_down` | CRIT | `eth_rpc_url`, `eth_ws_url`, `eth_beacon_api_url`, `tm_rpc_url` fail N rounds in a row | `fails_before_alert: 3` |
| `endpoint_stalled` | WARN | ETH head or Cosmos latest block older than X; Cosmos `catching_up` | `max_head_age_seconds: 120` |
| `wrong_network` | CRIT | `eth_chainId` != `chain_id` of the 08-wasm client; Cosmos network != `chainId` of SpectreClient | none |
| `spectre_client_expiry` | WARN / CRIT | `getPinnedSnapshot()` time + `trustingPeriod` - now | `warn_seconds: 2700`, `crit_seconds: 900` |
| `eth_client_expiry` | WARN / CRIT | `latest_slot` time + 1 sync-committee period - now | `warn_seconds: 2700`, `crit_seconds: 900` |
| `client_inactive` | CRIT | SpectreClient `isFrozen`; 08-wasm client status != `Active` | none |
| `packet_stuck` | WARN | Packet commitment still on the source after X, both directions; message names the stage (not received / ack not back / timed out, timeout not relayed); it keeps firing until the commitment is gone | `max_age_seconds: 1800` |
| `packet_timeout_unrefunded` | CRIT | Commitment still on the source after the packet's timeout + grace: user funds stuck | `grace_seconds: 600` |
| `relayer_down` | CRIT | Relayer status endpoint not answering, or a relayer loop silent for more than `factor` x its interval | `status_address: ""` (empty = config `status_address`), `loop_silence_factor: 3` |
| `wallet_balance` | WARN | Relayer ETH or Cosmos balance below minimum | `min_eth: "0.05"`, `min_cosmos: ""` |
| `misbehaviour` | CRIT, once | ETH: SpectreClient `ClientFrozen`, router `ICS02MisbehaviourSubmitted`. Cosmos: `client_misbehaviour` event of the 08-wasm client | none |
| `router_client_mismatch` | CRIT | `router.getClient(ics26_client_id)` != `spectre_client` in the config: the relayer updates the wrong client | none |
| `client_migration` | WARN, once | `ICS02ClientMigrationProposed` (with `executeAfter`), `ICS02ClientMigrated`, `ICS02ClientMigrationCancelled` for `ics26_client_id` | none |
| `beacon_finality_stalled` | WARN | Head slot more than X past the finalized epoch. The relayer relays finalized blocks only, so ETH -> Cosmos stops | `max_finality_lag_seconds: 1800` |
| `gas_above_cap` | WARN | Base fee + tip above the relayer's gas cap. The relayer then refuses new txs | `max_fee_per_gas_wei: ""`, `max_priority_fee_per_gas_wei: ""` (empty = `skipped`) |
| `tx_stuck_mempool` | WARN | `pending` nonce of the relayer ETH wallet above its `latest` nonce for more than X | `max_pending_seconds: 600` |
| `tx_reverted` | WARN, once | Relayer ETH tx with receipt `status = 0` (with revert reason); relayer Cosmos tx with `code != 0` | none |
| `relayer_role_lost` | CRIT | AccessManager `canCall(relayer wallet, router, selector)` false for a function the relayer needs (`recvPacket`, `ackPacket`, `timeoutPacket`, `updateApplicationState`, `updateConsensusState`) | none |
| `prover_down` | CRIT | gRPC `prover.v1.ProverService/Info` fails N times in a row. No prover = no SpectreClient update | `prover_addr: ""` (empty = `skipped`), `fails_before_alert: 3` |
| `paused` | WARN | Router or ICS20 `paused()`; `Paused` / `Unpaused` events | none |
| `admin_events` | WARN, once | Rights or code changed: every AccessManager event, `Upgraded` on router / ICS20 / beacons, SpectreClient `RoleGranted` / `RoleRevoked`, SignatureVerifier `BucketSet` | none |
| `escrow_rate_limit` | WARN | Escrow `getDailyUsage / getRateLimit` for a token >= X%. Over the cap, receives back to ETH revert | `warn_percent: 80` |
| `supply_mismatch` | CRIT | Amount minted on the other chain > amount escrowed on the home chain, both directions | `confirm_rounds: 2` |
| `wasm_checksum_changed` | WARN, once | 08-wasm client `checksum` differs from the last value (or from `expected_checksum` when set) | `expected_checksum: ""` |
| `duplicate_update` | INFO, once | Two updates of one client within <= N blocks: ETH two `ConsensusStateUpdated` (refreshes; the per-packet `updateApplicationState` does not count), Cosmos two `update_client` for the 08-wasm client. Wastes a proof and gas | `window_blocks: 2` |

Notes:

- Expiry thresholds stay under 1 h on purpose.
  - The relayer refreshes a client at 1 h before expiry (`relayer/relay/refresh.go` `needsRefresh`).
  - A threshold above 1 h fires on every refresh cycle, even when all is well.
  - 45 min = the relayer is 15 min late.
- Expiry formulas are the relayer's own: `CosmosClientExpiry` (`relayer/services/services.go`) and `ethClientExpiry` (`relayer/chain/cosmos/destination.go`).
- Packet sources:
  - Cosmos -> ETH: channel v2 `PacketCommitments` of `cosmos_wasm_client_id` (ABCI over `tm_rpc_url`).
  - ETH -> Cosmos: router `SendPacket` logs for `ics26_client_id`. First from `router_deploy_block`, then from the cursor in the state file.
- `relayer_down` needs the relayer's `status_address` set and the bot on the same host.
  - `status_address` is empty in the config today, so this check is `skipped`.
  - To turn it on, set `status_address` in the relayer config.
- `prover_down` calls `prover_addr` from the bot's host. When the relayer's `PROVER_ADDR` is `127.0.0.1:...`, the bot must run on the relayer's host too.
- Relayer wallet addresses are set once, in the `relayer` block of `alerts.json`.
  - Used by `wallet_balance`, `tx_stuck_mempool`, `tx_reverted`, `relayer_role_lost`.
  - Empty = these checks are `skipped`.
- Addresses missing from the config are read from the router at startup:
  - ICS20 = `router.getIBCApp("transfer")`.
  - AccessManager = `router.authority()`.
  - Escrow = `ics20.getEscrow(ics26_client_id)`.
- Events: each event check keeps its own cursor in the state file. One failing check does not make another miss events.
  - On the first run the cursor starts at head. Old events are not alerted.
  - Packets and the token list are read from `router_deploy_block`.
- `gas_above_cap` takes the same values as `ETH_MAX_FEE_PER_GAS` and `ETH_MAX_PRIORITY_FEE_PER_GAS` in the relayer's `.env`. The bot does not read the relayer's `.env`: it holds private keys.
  - The relayer's rule: a first send is refused when base fee + tip is above the cap (`relayer/transaction/feecap.go`).
- `supply_mismatch`:
  - ETH-native token: escrow balance on ETH >= supply of the matching `ibc/...` denom on Cosmos.
  - Cosmos-native token: balance of the `transfer/<cosmos_wasm_client_id>` escrow address on Cosmos >= `totalSupply` of the IBCERC20 on ETH.
  - In normal operation this always holds: lock before mint, burn before unlock.
  - The two chains cannot be read at the same instant, so it alerts only after `confirm_rounds` failing rounds in a row.
  - Token list found automatically: ETH `IBCERC20ContractCreated` events, and Cosmos transfer `Denoms` whose trace starts with `transfer/<cosmos_wasm_client_id>`.
  - Tokens behind an ERC20 lockbox adapter are not checked yet.
- `escrow_rate_limit` uses the ETH-native token list above. A rate limit of 0 means unlimited and is skipped.

## Notify

Every option is on by default. Turn each off in `alerts.json`.

| Key | Default | Behaviour |
| --- | --- | --- |
| `slack` | `true` | Send through the Slack app; `false` = Slack off. All apps off = log only. `discord`, `telegram` later |
| `slack_mentions` | `true` | Answer mentions in Slack (needs `SLACK_APP_TOKEN`; without it the bot only logs a warning) |
| `repeat_seconds` | `7200` | Re-send a still-firing alert; `0` = never |
| `resolved_message` | `true` | Send "resolved" when an alert clears |
| `mention_here_on_crit` | `true` | Add `@here` to CRIT |
| `suppress_when_endpoint_down` | `true` | While `endpoint_down` fires for an endpoint, checks that need it send nothing |
| `check_error_alert` | `true` | WARN when a check errors 5 rounds in a row (a blind spot otherwise) |
| `startup_message` | `true` | On start: checks on, checks `skipped` |
| `daily_summary` | `true` | One short message a day: one line per firing alert or check that does not run, one ✅ line for the checks that are OK, with both clients' trust left, open packets and the relayer wallets' balances. No message that day = the bot is dead |
| `daily_summary_utc` | `"08:00"` | When to send the summary (UTC) |

- An alert is identified by `check + Finding.Key`.
- It is sent when it starts firing, again every `repeat_seconds`, and once when it clears.
- A finding with `Once = true` is sent once only.
- Alert state lives in the state file, so a restart does not re-send everything.
- Message titles name the two chains the light clients track, e.g. `cosmoshub-4 <-> Sepolia (11155111)`; until they are read, the two client ids. gRPC `relay_path` is always the two client ids.
- The startup message and `status` also have a `Clients:` line: on which chain each client id lives. `status` shows every check's status line; the daily summary does not.

## alerts.json example

```json
{
  "interval_seconds": 60,
  "relayer": {
    "eth_address": "",
    "cosmos_address": ""
  },
  "checks": {
    "endpoint_down":             { "enabled": true, "fails_before_alert": 3 },
    "endpoint_stalled":          { "enabled": true, "max_head_age_seconds": 120 },
    "wrong_network":             { "enabled": true },
    "spectre_client_expiry":     { "enabled": true, "warn_seconds": 2700, "crit_seconds": 900 },
    "eth_client_expiry":         { "enabled": true, "warn_seconds": 2700, "crit_seconds": 900 },
    "client_inactive":           { "enabled": true },
    "packet_stuck":              { "enabled": true, "max_age_seconds": 1800 },
    "packet_timeout_unrefunded": { "enabled": true, "grace_seconds": 600 },
    "relayer_down":              { "enabled": true, "status_address": "", "loop_silence_factor": 3 },
    "wallet_balance":            { "enabled": true, "min_eth": "0.05", "min_cosmos": "" },
    "misbehaviour":              { "enabled": true },
    "router_client_mismatch":    { "enabled": true },
    "client_migration":          { "enabled": true },
    "beacon_finality_stalled":   { "enabled": true, "max_finality_lag_seconds": 1800 },
    "gas_above_cap":             { "enabled": true, "max_fee_per_gas_wei": "", "max_priority_fee_per_gas_wei": "" },
    "tx_stuck_mempool":          { "enabled": true, "max_pending_seconds": 600 },
    "tx_reverted":               { "enabled": true },
    "relayer_role_lost":         { "enabled": true },
    "prover_down":               { "enabled": true, "prover_addr": "", "fails_before_alert": 3 },
    "paused":                    { "enabled": true },
    "admin_events":              { "enabled": true },
    "escrow_rate_limit":         { "enabled": true, "warn_percent": 80 },
    "supply_mismatch":           { "enabled": true, "confirm_rounds": 2 },
    "wasm_checksum_changed":     { "enabled": true, "expected_checksum": "" },
    "duplicate_update":          { "enabled": true, "window_blocks": 2 }
  },
  "notify": {
    "slack": true,
    "slack_mentions": true,
    "repeat_seconds": 7200,
    "resolved_message": true,
    "mention_here_on_crit": true,
    "suppress_when_endpoint_down": true,
    "check_error_alert": true,
    "startup_message": true,
    "daily_summary": true,
    "daily_summary_utc": "08:00"
  }
}
```

## gRPC query server

- Read-only. For people and tools to ask what the bot sees.
- Binds `127.0.0.1` by default.
- Server reflection on, so `grpcurl` works without the proto file. Also serves `grpc.health.v1`.

```proto
service AioBotService {
  rpc Status(StatusRequest) returns (StatusResponse);     // bot info + every check's last result
  rpc ListAlerts(ListAlertsRequest) returns (ListAlertsResponse); // firing alerts
  rpc GetCheck(GetCheckRequest) returns (CheckStatus);    // one check by name
}

message CheckStatus {
  string name = 1;
  string state = 2;          // ok | firing | skipped | error | disabled | blocked | pending
  string severity = 3;
  repeated Finding findings = 4;
  google.protobuf.Timestamp last_run = 5;
  string skip_reason = 6;
  string error = 7;          // the error (state error) or the down endpoints (state blocked)
}
```

`StatusResponse` also carries: version, config path + sha256, start time, last round time.

```bash
grpcurl -plaintext 127.0.0.1:50070 aiobot.v1.AioBotService/Status
```

## Layout

```text
aio-bot/
├── go.mod             # module aio-bot; replace relayer => ../relayer (as attestor/ does)
├── main.go            # cobra: run | check | notify-test
├── config/            # relayer config (fields the bot needs, L1 only) + alerts.json + env
├── chain/             # ETH/Cosmos/beacon clients, contract addresses, chain names, packets and tokens shared by checks
├── checks/            # registry.go + one file per check
├── engine/            # loop, alert state, repeat, suppression, state file
├── notify/            # startup message, daily summary, fan-out to every enabled app
├── commands/          # replies to mentions: help, status, alerts, checks, check <name>
├── app/
│   └── slack/         # Slack app: chat.postMessage, mention replies over Socket Mode (later app/discord/, app/telegram/)
├── grpcapi/           # aiobot.v1 proto (code generated by aiobotpb/generate.sh) + server
├── alerts.example.json
└── .env.example
```

- Reused from the relayer: bindings (`spectreclient`, `ics26router`, `ics20transfer`), `client.GetClientStatus`, `client.EthereumClientState`, `services.IsEVMRevert`, `status.Fetch`, `proverclient/proverpb` (calls `Info`).
- The relayer's `ethClientExpiry` is unexported, so the bot rewrites that formula in `checks/client_expiry.go`.
- The relayer's config struct lives in package `main` and cannot be imported. The bot parses the fields it needs itself.
- A test loads `relayer/config.ethereum.example.json` to catch relayer config format changes.
