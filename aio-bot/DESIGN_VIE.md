# Thiết kế aio-bot

Bản tiếng Việt của `DESIGN.md`. Sửa file này thì sửa cả file kia.

aio-bot là một binary chạy riêng. Bot theo dõi một relay path của Spectre và gửi cảnh báo lên Slack.

## Phạm vi

- Mỗi bot theo dõi một config relayer, tức một relay path. Quy tắc này giống relayer.
- Chỉ hỗ trợ L1: Cosmos <-> Ethereum.
- Bot chỉ đọc chain và relayer. Bot không ký, không gửi transaction, không đọc private key.

## Các file

| File | Mặc định | Nội dung |
| --- | --- | --- |
| Config relayer | `relayer/config.json` | Cùng format với `relayer/config.json`. Bot không bao giờ sửa file này |
| Config cảnh báo | `aio-bot/alerts.json` | Check cái gì và gửi cảnh báo thế nào (xem bên dưới) |
| State | `aio-bot/state.json` | Cảnh báo đang bật, lần gửi gần nhất, cursor đọc event, thời điểm thấy packet lần đầu |
| Env file | không có | Token và channel của app nhận cảnh báo (xem mục Env file) |

- `alerts.json` không bắt buộc. Thiếu file hoặc thiếu mục nào thì dùng mặc định, tức là bật hết.
- Tên check không tồn tại trong `alerts.json` thì bot báo lỗi lúc khởi động. Nhờ vậy gõ sai tên không làm check bị bỏ qua mà không ai biết.
- Đường dẫn mặc định tính từ thư mục đang chạy lệnh, giống relayer.

## Env file

Bản đầu chỉ có Slack. Discord và Telegram thêm sau, mỗi app một thư mục `app/<tên>/`.

```bash
# aio-bot/.env  (git đã bỏ qua *.env; bản mẫu là aio-bot/.env.example)
SLACK_OAUTH_TOKEN=xoxb-...             # Bot User OAuth Token của Slack app
SLACK_CHANNELS=C0123ABCD,C0456EFGH     # channel ID, cách nhau bằng dấu phẩy
SLACK_APP_TOKEN=xapp-...               # không bắt buộc: token app-level (connections:write), để trả lời mention
```

- Slack app cần scope `chat:write`. Invite app vào từng channel (`/invite @<tên app>`).
- Bot gửi bằng `chat.postMessage`. Mọi channel nhận mọi tin. Tin đến được ít nhất một channel là đã gửi: channel từ chối thì bot ghi log, channel đó mất tin này, bot không gửi lại.
- Có `SLACK_APP_TOKEN` thì bot trả lời khi được mention, qua Socket Mode: bot tự mở WebSocket tới Slack, không cần URL public.
  - Trong Slack app: bật Socket Mode, rồi thêm bot event `app_mention` (scope `app_mentions:read`).
  - Lệnh: `help`, `status`, `alerts`, `checks`, `check <tên>`. Chỉ mention mà không có lệnh = `help`.
  - Bot trả lời trong thread của tin mention, và chỉ trả lời trong các channel của `SLACK_CHANNELS`.
- `notify.slack` là `true` mà thiếu `SLACK_OAUTH_TOKEN` hoặc `SLACK_CHANNELS` thì bot báo lỗi lúc khởi động. Không để cảnh báo đi vào chỗ không ai đọc.
- App sau này dùng cùng interface:

```go
type App interface {
    Name() string                             // "slack"; trùng key trong notify
    Send(ctx context.Context, msg Message) error
}
```

## CLI

```text
aio-bot run         [flags]   # vòng lặp chính
aio-bot check       [flags]   # chạy một vòng, in kết quả, exit 1 nếu có WARN/CRIT hoặc check lỗi (để thử config)
aio-bot notify-test [flags]   # gửi một tin thử tới mọi app đang bật
```

| Flag | Mặc định | Ý nghĩa |
| --- | --- | --- |
| `--config` | `relayer/config.json` | Config relayer |
| `--alerts` | `aio-bot/alerts.json` | Config cảnh báo |
| `--state-file` | `aio-bot/state.json` | State |
| `--env-file` | trống | Chỉ đọc env từ file khi có flag này (giống relayer) |
| `--grpc-addr` | `127.0.0.1:50070` | gRPC server của bot để query trạng thái; trống = tắt |

## Checks

Mỗi check là một file trong `checks/` và tự đăng ký. Phần engine không biết tên check nào cả.

```go
type Check interface {
    Name() string                               // tên trong alerts.json
    Defaults() json.RawMessage                  // tham số mặc định
    Init(env *chain.Env, params json.RawMessage) error // trả ErrSkip khi thiếu dữ liệu bắt buộc
    Needs() []chain.Endpoint                           // các endpoint check này đọc
    Run(ctx context.Context) []Finding
}

// Tùy chọn: Err() error báo check lỗi cả vòng; DownEndpoints() cho biết endpoint nào đang chết (endpoint_down).

type Finding struct {
    Key      string   // id cố định trong check, ví dụ "eth_rpc_url", "cosmos->eth/42"
    Severity Severity // OK, INFO, WARN, CRIT
    Message  string
    Once     bool     // event: gửi một lần, không gửi lại, không có tin "đã ổn"
}
```

Thêm một check = thêm một file + một dòng trong bảng dưới. Không phải sửa chỗ nào khác.

- Check đang bật mà thiếu dữ liệu (ví dụ chưa có địa chỉ ví) thì ở trạng thái `skipped`, không phải lỗi.
- Các check `skipped` được liệt kê trong tin khởi động, tin tóm tắt hằng ngày và gRPC `Status`.
- Check trả lỗi thì vòng đó có trạng thái `error`. Bot vẫn chạy tiếp.
- Check dựa trên event trả Finding có `Once = true`. Bảng dưới ghi "1 lần".

### Checks trong v1

| Tên | Mức | Phát hiện gì | Tham số mặc định |
| --- | --- | --- | --- |
| `endpoint_down` | CRIT | `eth_rpc_url`, `eth_ws_url`, `eth_beacon_api_url`, `tm_rpc_url` lỗi N vòng liên tiếp | `fails_before_alert: 3` |
| `endpoint_stalled` | WARN | Head ETH hoặc block mới nhất của Cosmos cũ hơn X; Cosmos `catching_up` | `max_head_age_seconds: 120` |
| `wrong_network` | CRIT | `eth_chainId` khác `chain_id` của client 08-wasm; network Cosmos khác `chainId` của SpectreClient | không có |
| `spectre_client_expiry` | WARN / CRIT | Thời điểm `getPinnedSnapshot()` + `trustingPeriod` - bây giờ | `warn_seconds: 2700`, `crit_seconds: 900` |
| `eth_client_expiry` | WARN / CRIT | Thời điểm của `latest_slot` + 1 sync-committee period - bây giờ | `warn_seconds: 2700`, `crit_seconds: 900` |
| `client_inactive` | CRIT | SpectreClient `isFrozen`; status của client 08-wasm khác `Active` | không có |
| `packet_stuck` | WARN | Commitment của packet vẫn còn ở chain nguồn sau X, cả hai chiều; tin báo nói rõ bước đang kẹt (chưa nhận / ack chưa về / đã quá timeout, timeout chưa được relay); cảnh báo còn bật tới khi commitment mất | `max_age_seconds: 1800` |
| `packet_timeout_unrefunded` | CRIT | Commitment vẫn còn sau timeout của packet + grace: tiền người dùng đang kẹt | `grace_seconds: 600` |
| `relayer_down` | CRIT | Status endpoint của relayer không trả lời, hoặc một loop của relayer im lâu hơn `factor` x chu kỳ của nó | `status_address: ""` (trống thì lấy `status_address` trong config), `loop_silence_factor: 3` |
| `wallet_balance` | WARN | Số dư ETH hoặc Cosmos của relayer dưới mức tối thiểu | `min_eth: "0.05"`, `min_cosmos: ""` |
| `misbehaviour` | CRIT, 1 lần | ETH: event `ClientFrozen` của SpectreClient, `ICS02MisbehaviourSubmitted` của router. Cosmos: event `client_misbehaviour` của client 08-wasm | không có |
| `router_client_mismatch` | CRIT | `router.getClient(ics26_client_id)` khác `spectre_client` trong config: relayer đang update nhầm client | không có |
| `client_migration` | WARN, 1 lần | Event `ICS02ClientMigrationProposed` (kèm `executeAfter`), `ICS02ClientMigrated`, `ICS02ClientMigrationCancelled` của `ics26_client_id` | không có |
| `beacon_finality_stalled` | WARN | Head slot cách epoch đã finalize quá X. Relayer chỉ relay block đã finalize, nên chiều ETH -> Cosmos dừng | `max_finality_lag_seconds: 1800` |
| `gas_above_cap` | WARN | Base fee + tip lớn hơn trần gas của relayer. Lúc đó relayer từ chối gửi tx mới | `max_fee_per_gas_wei: ""`, `max_priority_fee_per_gas_wei: ""` (trống = `skipped`) |
| `tx_stuck_mempool` | WARN | Nonce `pending` của ví ETH relayer lớn hơn nonce `latest` quá X | `max_pending_seconds: 600` |
| `tx_reverted` | WARN, 1 lần | Tx của ví ETH relayer có receipt `status = 0` (kèm lý do revert); tx Cosmos của ví relayer có `code != 0` | không có |
| `relayer_role_lost` | CRIT | AccessManager `canCall(ví relayer, router, selector)` trả false cho một hàm relayer cần (`recvPacket`, `ackPacket`, `timeoutPacket`, `updateApplicationState`, `updateConsensusState`) | không có |
| `prover_down` | CRIT | Gọi gRPC `prover.v1.ProverService/Info` lỗi N lần liên tiếp. Không có prover thì không update được SpectreClient | `prover_addr: ""` (trống = `skipped`), `fails_before_alert: 3` |
| `paused` | WARN | Router hoặc ICS20 đang `paused()`; event `Paused` / `Unpaused` | không có |
| `admin_events` | WARN, 1 lần | Event đổi quyền hoặc đổi code: mọi event của AccessManager, `Upgraded` của router / ICS20 / beacon, `RoleGranted` / `RoleRevoked` của SpectreClient, `BucketSet` của SignatureVerifier | không có |
| `escrow_rate_limit` | WARN | `getDailyUsage / getRateLimit` của escrow cho một token >= X%. Vượt cap thì nhận token về ETH bị revert | `warn_percent: 80` |
| `supply_mismatch` | CRIT | Lượng mint ở chain bên kia lớn hơn lượng escrow ở chain gốc, cả hai chiều | `confirm_rounds: 2` |
| `wasm_checksum_changed` | WARN, 1 lần | `checksum` của client 08-wasm khác giá trị lần trước (hoặc khác `expected_checksum` nếu có đặt) | `expected_checksum: ""` |
| `duplicate_update` | INFO, 1 lần | Hai lần update cùng một client trong <= N block: ETH 2 event `ConsensusStateUpdated` (refresh; `updateApplicationState` cho từng packet không tính), Cosmos 2 event `update_client` của client 08-wasm. Tốn thêm proof và gas | `window_blocks: 2` |

Ghi chú:

- Ngưỡng hết hạn cố ý để dưới 1 h.
  - Relayer tự refresh client khi còn 1 h (`relayer/relay/refresh.go` `needsRefresh`).
  - Ngưỡng cao hơn 1 h thì bot báo ở mọi chu kỳ refresh, dù mọi thứ vẫn ổn.
  - Báo ở 45 phút nghĩa là relayer đã trễ 15 phút.
- Công thức hết hạn lấy y như relayer: `CosmosClientExpiry` (`relayer/services/services.go`) và `ethClientExpiry` (`relayer/chain/cosmos/destination.go`).
- Nguồn dữ liệu packet:
  - Cosmos -> ETH: channel v2 `PacketCommitments` của `cosmos_wasm_client_id` (ABCI qua `tm_rpc_url`).
  - ETH -> Cosmos: log `SendPacket` của router cho `ics26_client_id`. Lần đầu đọc từ `router_deploy_block`, sau đó đọc tiếp từ cursor trong state file.
- `relayer_down` cần relayer đặt `status_address`, và bot phải chạy cùng máy với relayer.
  - Hiện `status_address` trong config đang trống, nên check này bị `skipped`.
  - Muốn bật thì đặt `status_address` trong config relayer.
- `prover_down` gọi `prover_addr` từ máy chạy bot. `PROVER_ADDR` của relayer là `127.0.0.1:...` thì bot cũng phải chạy cùng máy với relayer.
- Địa chỉ ví relayer đặt một lần ở mục `relayer` của `alerts.json`.
  - Dùng cho `wallet_balance`, `tx_stuck_mempool`, `tx_reverted`, `relayer_role_lost`.
  - Trống thì các check này bị `skipped`.
- Địa chỉ không có trong config thì bot tự đọc từ router lúc khởi động:
  - ICS20 = `router.getIBCApp("transfer")`.
  - AccessManager = `router.authority()`.
  - Escrow = `ics20.getEscrow(ics26_client_id)`.
- Event: mỗi check event giữ cursor riêng trong state file. Một check lỗi không làm check khác bỏ sót event.
  - Lần chạy đầu, cursor bắt đầu ở head. Event cũ không bị báo.
  - Riêng packet và danh sách token thì đọc từ `router_deploy_block`.
- `gas_above_cap` dùng đúng giá trị `ETH_MAX_FEE_PER_GAS` và `ETH_MAX_PRIORITY_FEE_PER_GAS` trong `.env` của relayer. Bot không đọc file `.env` của relayer vì file đó có private key.
  - Luật của relayer: không gửi tx đầu tiên nếu base fee + tip vượt trần (`relayer/transaction/feecap.go`).
- `supply_mismatch`:
  - Token gốc ETH: số dư của escrow trên ETH phải >= tổng cung của denom `ibc/...` tương ứng trên Cosmos.
  - Token gốc Cosmos: số dư của escrow address `transfer/<cosmos_wasm_client_id>` trên Cosmos phải >= `totalSupply` của IBCERC20 trên ETH.
  - Lúc chạy bình thường, luật này luôn đúng: khoá token trước rồi mới mint, burn trước rồi mới mở khoá.
  - Hai chain không đọc được cùng lúc, nên chỉ báo khi sai `confirm_rounds` vòng liên tiếp.
  - Danh sách token tự tìm: event `IBCERC20ContractCreated` trên ETH, và `Denoms` của transfer trên Cosmos có trace bắt đầu bằng `transfer/<cosmos_wasm_client_id>`.
  - Token đi qua ERC20 lockbox adapter chưa được check.
- `escrow_rate_limit` dùng danh sách token gốc ETH ở trên. Rate limit = 0 nghĩa là không giới hạn, bỏ qua.

## Notify

Mọi tuỳ chọn mặc định đều bật. Tắt từng cái trong `alerts.json`.

| Key | Mặc định | Hoạt động |
| --- | --- | --- |
| `slack` | `true` | Gửi qua Slack app; `false` = tắt Slack. Tắt hết app = chỉ ghi log. Sau này thêm `discord`, `telegram` |
| `slack_mentions` | `true` | Trả lời khi được mention trên Slack (cần `SLACK_APP_TOKEN`; thiếu token thì bot chỉ ghi warning) |
| `repeat_seconds` | `7200` | Gửi lại cảnh báo nếu lỗi vẫn còn; `0` = không gửi lại |
| `resolved_message` | `true` | Gửi tin "đã ổn" khi hết lỗi |
| `mention_here_on_crit` | `true` | Thêm `@here` cho CRIT |
| `suppress_when_endpoint_down` | `true` | Khi `endpoint_down` đang báo cho một endpoint, các check cần endpoint đó không gửi gì |
| `check_error_alert` | `true` | Báo WARN khi một check lỗi 5 vòng liên tiếp (nếu không thì đó là chỗ mù) |
| `startup_message` | `true` | Lúc khởi động: các check đang bật, các check bị `skipped` |
| `daily_summary` | `true` | Mỗi ngày một tin ngắn: mỗi cảnh báo đang bật hoặc check không chạy một dòng, các check bình thường gộp một dòng ✅, kèm thời gian tin cậy còn lại của hai client, số packet đang chờ và số dư hai ví relayer. Ngày nào không có tin này = bot đã chết |
| `daily_summary_utc` | `"08:00"` | Giờ gửi tin tóm tắt (UTC) |

- Mỗi cảnh báo được nhận diện bằng `check + Finding.Key`.
- Bot gửi khi cảnh báo bắt đầu, gửi lại sau mỗi `repeat_seconds`, và gửi một lần khi hết lỗi.
- Finding có `Once = true` chỉ gửi một lần.
- Trạng thái cảnh báo lưu trong state file. Khởi động lại không gửi lại mọi thứ.
- Tiêu đề tin ghi tên hai chain mà hai light client theo dõi, ví dụ `cosmoshub-4 <-> Sepolia (11155111)`. Chưa đọc được thì ghi hai client ID. gRPC `relay_path` luôn là hai client ID.
- Tin khởi động và lệnh `status` có thêm dòng `Clients:`: mỗi client ID nằm trên chain nào. `status` in dòng trạng thái của từng check; tin tóm tắt hằng ngày thì không.

## Ví dụ alerts.json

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

- Chỉ đọc. Dùng để người hoặc tool khác hỏi bot đang thấy gì.
- Mặc định chỉ nghe ở `127.0.0.1`.
- Bật server reflection, nên `grpcurl` dùng được mà không cần file proto. Có thêm `grpc.health.v1`.

```proto
service AioBotService {
  rpc Status(StatusRequest) returns (StatusResponse);     // thông tin bot + kết quả gần nhất của mọi check
  rpc ListAlerts(ListAlertsRequest) returns (ListAlertsResponse); // các cảnh báo đang bật
  rpc GetCheck(GetCheckRequest) returns (CheckStatus);    // một check theo tên
}

message CheckStatus {
  string name = 1;
  string state = 2;          // ok | firing | skipped | error | disabled | blocked | pending
  string severity = 3;
  repeated Finding findings = 4;
  google.protobuf.Timestamp last_run = 5;
  string skip_reason = 6;
  string error = 7;          // lỗi (state error) hoặc endpoint đang chết (state blocked)
}
```

`StatusResponse` có thêm: version, đường dẫn config + sha256, thời điểm khởi động, thời điểm chạy vòng gần nhất.

```bash
grpcurl -plaintext 127.0.0.1:50070 aiobot.v1.AioBotService/Status
```

## Layout

```text
aio-bot/
├── go.mod             # module aio-bot; replace relayer => ../relayer (giống attestor/)
├── main.go            # cobra: run | check | notify-test
├── config/            # config relayer (chỉ các field bot cần, chỉ L1) + alerts.json + env
├── chain/             # client ETH/Cosmos/beacon, địa chỉ contract, tên hai chain, packet và token mà nhiều check dùng chung
├── checks/            # registry.go + mỗi check một file
├── engine/            # vòng lặp, trạng thái cảnh báo, gửi lại, chặn báo, state file
├── notify/            # tin khởi động, tin tóm tắt hằng ngày, gửi tới mọi app đang bật
├── commands/          # trả lời mention: help, status, alerts, checks, check <tên>
├── app/
│   └── slack/         # Slack app: chat.postMessage, trả lời mention qua Socket Mode (sau này thêm app/discord/, app/telegram/)
├── grpcapi/           # proto aiobot.v1 (sinh code bằng aiobotpb/generate.sh) + server
├── alerts.example.json
└── .env.example
```

- Dùng lại từ relayer: bindings (`spectreclient`, `ics26router`, `ics20transfer`), `client.GetClientStatus`, `client.EthereumClientState`, `services.IsEVMRevert`, `status.Fetch`, `proverclient/proverpb` (gọi `Info`).
- `ethClientExpiry` của relayer chưa được export, nên bot viết lại công thức này trong `checks/client_expiry.go`.
- Struct config của relayer nằm trong package `main`, không import được. Bot tự parse các field nó cần.
- Một test đọc `relayer/config.ethereum.example.json` để phát hiện khi format config của relayer thay đổi.
