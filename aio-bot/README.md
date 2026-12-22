# aio-bot

Slack alert bot for one Spectre relay path (Cosmos <-> Ethereum). It reads the relayer's `config.json`, runs 25 checks every 60 s (clients, packets, funds, relayer wallet, endpoints) and posts alerts to Slack.

Read-only: it never signs or sends a transaction and never reads a private key.

Every check and option: [DESIGN.md](DESIGN.md) (Vietnamese: [DESIGN_VIE.md](DESIGN_VIE.md)).

## Requirements

- This repository: the build uses `../relayer` (`replace` in [go.mod](go.mod)). The built binary runs on its own.
- Go, at the version in [go.mod](go.mod).
- The relayer config of the path. It needs a `cosmos -> ethereum` module with `tm_rpc_url`, `eth_rpc_url`, `ics26_address`, `ics26_client_id`, `cosmos_wasm_client_id`, `spectre_client`. L2 paths are not supported.
- A Slack app (below).
- `prover_down` and `relayer_down` call the prover and the relayer from the bot's host. When the relayer uses `127.0.0.1` addresses, run the bot on the relayer's host.

## Slack app

1. Create an app at <https://api.slack.com/apps>. Bot token scope: `chat:write`. Install it to the workspace, copy the Bot User OAuth Token (`xoxb-...`).
2. In each alert channel: `/invite @<app name>`. Copy the channel ID from the channel details.
3. Optional, to answer mentions (`@<app name> status`):
   - Turn on Socket Mode. Create an app-level token (`xapp-...`) with `connections:write`.
   - Event Subscriptions > Subscribe to bot events > `app_mention` (scope `app_mentions:read`). Reinstall the app.

## Configure

Run every command from the repository root: the default paths are relative to it.

```bash
cp aio-bot/.env.example aio-bot/.env && chmod 600 aio-bot/.env
# fill SLACK_OAUTH_TOKEN, SLACK_CHANNELS (channel IDs, comma-separated), optional SLACK_APP_TOKEN
```

| File | Flag | Default | Content |
| --- | --- | --- | --- |
| Relayer config | `--config` | `relayer/config.json` | The path to watch. Never edited |
| Alerts config | `--alerts` | `aio-bot/alerts.json` | Checks, thresholds, notify options. Missing file = every check on, with defaults |
| Env file | `--env-file` | none | Slack tokens and channels. Read only when the flag is given; the environment wins over the file |
| State | `--state-file` | `aio-bot/state.json` | Firing alerts, event cursors. Keep it across restarts |

`aio-bot/alerts.json` in the repo holds the Realio <-> Sepolia values. For another path, copy [alerts.example.json](alerts.example.json) and pass `--alerts`.

Set what the bot cannot read from the chains. Empty = the check is `skipped`:

| Key | Value | Check |
| --- | --- | --- |
| `relayer.eth_address` | Relayer ETH wallet | `wallet_balance`, `tx_stuck_mempool`, `tx_reverted`, `relayer_role_lost` |
| `relayer.cosmos_address` | Relayer Cosmos wallet | `tx_reverted`; `wallet_balance` with `min_cosmos` (amount + denom, e.g. `1000000000000000000ario`) |
| `checks.gas_above_cap.max_fee_per_gas_wei`, `max_priority_fee_per_gas_wei` | Relayer's `ETH_MAX_FEE_PER_GAS`, `ETH_MAX_PRIORITY_FEE_PER_GAS` | `gas_above_cap` |
| `checks.prover_down.prover_addr` | Relayer's `PROVER_ADDR` | `prover_down` |
| `status_address` in the relayer config (or `checks.relayer_down.status_address`) | Relayer status endpoint | `relayer_down` |

## Build

```bash
cd aio-bot
CGO_ENABLED=0 go build -ldflags "-X main.version=$(git describe --tags --always)" -o aio-bot .
cd ..
./aio-bot/aio-bot --version
```

The binary `aio-bot/aio-bot` is git-ignored.

## Check the setup

```bash
./aio-bot/aio-bot check --config relayer/config.json
./aio-bot/aio-bot notify-test --config relayer/config.json --env-file aio-bot/.env
```

- `check`: runs every check once, prints one line per check (`OK`, `WARN`, `CRIT`, `ERR`, `--` = skipped), sends nothing, writes nothing.
  - Exit `0` = nothing at WARN or above; `1` = a WARN/CRIT or a failed check; `2` = cannot run (bad config, missing file).
- `notify-test`: one test message to every channel. Prints `test message sent to slack`. A channel that refuses it (app not invited) makes it fail and names the channel.

## Run

```bash
# Foreground. Ctrl-C stops it.
./aio-bot/aio-bot run --config relayer/config.json --env-file aio-bot/.env

# Background, log to a file (git ignores *.log).
nohup ./aio-bot/aio-bot run --config relayer/config.json --env-file aio-bot/.env >> aio-bot/aio-bot.log 2>&1 &
tail -f aio-bot/aio-bot.log
```

- On start: Slack gets the startup message (checks on, checks skipped). The log shows `aio-bot started`, `grpc query server`, and `slack mentions: connected` when mentions are on.
- Then one round every `interval_seconds` (60). Every message sent is also logged (`msg=message`).
- A daily summary at 08:00 UTC. No summary that day = the bot is dead.

Ask what the bot sees:

- Slack: `@<app name> status`. Also `alerts`, `checks`, `check <name>`, `help`.
- gRPC, read-only, on `127.0.0.1:50070` (`--grpc-addr`, empty = off):

  ```bash
  grpcurl -plaintext 127.0.0.1:50070 aiobot.v1.AioBotService/Status
  ```

## Stop, restart, upgrade

```bash
pkill -TERM -f 'aio-bot/aio-bot run'   # the log ends with "aio-bot stopped"
```

- Restart = stop, then the `run` command again.
- The relayer config, `alerts.json` and the env file are read at start only: restart after editing them.
- Every start posts the startup message.
- `state.json` keeps firing alerts and event cursors: a restart does not re-send alerts, and events from while the bot was down are read after it.
- Deleting `state.json` moves the event cursors to the chain head: events before that are never alerted.
- Upgrade: `git pull`, build, restart.

## Development

```bash
cd aio-bot
go test -race -count=1 ./...
```

- New check = one file in `checks/` + one row in both DESIGN files + one entry in `alerts.example.json`. A test fails when they drift.
- gRPC: edit `grpcapi/aiobotpb/proto/aiobot/v1/aiobot.proto`, then run `grpcapi/aiobotpb/generate.sh` (protoc-gen-go v1.36.11, protoc-gen-go-grpc v1.5.1).
