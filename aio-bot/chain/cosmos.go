package chain

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"time"

	relayerclient "relayer/client"

	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/cosmos/cosmos-sdk/types/query"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	ibcwasmtypes "github.com/cosmos/ibc-go/modules/light-clients/08-wasm/v10/types"
	transfertypes "github.com/cosmos/ibc-go/v10/modules/apps/transfer/types"
	clienttypes "github.com/cosmos/ibc-go/v10/modules/core/02-client/types"
	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
)

const (
	pageLimit = 100
	maxPages  = 50
)

// abciQuery runs one gRPC query over the CometBFT RPC (ABCI), the way the
// relayer queries Cosmos.
func (e *Env) abciQuery(ctx context.Context, path string, req, resp proto.Message) error {
	data, err := proto.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	cctx, cancel := e.Ctx(ctx)
	defer cancel()
	res, err := e.Cosmos.ABCIQuery(cctx, path, data)
	if err != nil {
		return fmt.Errorf("query %s: %w", path, err)
	}
	if res.Response.Code != 0 {
		return fmt.Errorf("query %s: code %d: %s", path, res.Response.Code, res.Response.Log)
	}
	if err := proto.Unmarshal(res.Response.Value, resp); err != nil {
		return fmt.Errorf("unmarshal %s: %w", path, err)
	}
	return nil
}

// CosmosStatus is the CometBFT node status.
type CosmosStatus struct {
	Network         string
	LatestHeight    int64
	LatestBlockTime time.Time
	CatchingUp      bool
}

// CosmosStatus reads /status once per round.
func (e *Env) CosmosStatus(ctx context.Context) (CosmosStatus, error) {
	return e.cosmosStatus.get(e.Round(), func() (CosmosStatus, error) {
		cctx, cancel := e.Ctx(ctx)
		defer cancel()
		st, err := e.Cosmos.Status(cctx)
		if err != nil {
			return CosmosStatus{}, fmt.Errorf("cosmos status: %w", err)
		}
		return CosmosStatus{
			Network:         st.NodeInfo.Network,
			LatestHeight:    st.SyncInfo.LatestBlockHeight,
			LatestBlockTime: st.SyncInfo.LatestBlockTime.UTC(),
			CatchingUp:      st.SyncInfo.CatchingUp,
		}, nil
	})
}

// WasmClient is the 08-wasm Ethereum light client on Cosmos.
type WasmClient struct {
	Checksum []byte
	State    relayerclient.EthereumClientState
}

// SlotTime is the beacon time of a slot, by the client state's own genesis.
func (w WasmClient) SlotTime(slot uint64) (time.Time, bool) {
	s := w.State
	if slot <= s.GenesisSlot {
		return time.Unix(int64(s.GenesisTime), 0).UTC(), true
	}
	elapsed := new(big.Int).Mul(new(big.Int).SetUint64(slot-s.GenesisSlot), new(big.Int).SetUint64(s.SecondsPerSlot))
	total := elapsed.Add(elapsed, new(big.Int).SetUint64(s.GenesisTime))
	if !total.IsInt64() {
		return time.Time{}, false
	}
	return time.Unix(total.Int64(), 0).UTC(), true
}

// SyncCommitteePeriod is one sync-committee period of the client's chain.
func (w WasmClient) SyncCommitteePeriod() (time.Duration, bool) {
	s := w.State
	secs := new(big.Int).SetUint64(s.EpochsPerSyncCommitteePeriod)
	secs.Mul(secs, new(big.Int).SetUint64(s.SlotsPerEpoch))
	secs.Mul(secs, new(big.Int).SetUint64(s.SecondsPerSlot))
	if secs.Sign() == 0 || !secs.IsInt64() || secs.Int64() > int64(1<<62)/int64(time.Second) {
		return 0, false
	}
	return time.Duration(secs.Int64()) * time.Second, true
}

// WasmClient reads the 08-wasm client state once per round.
func (e *Env) WasmClient(ctx context.Context) (WasmClient, error) {
	return e.wasm.get(e.Round(), func() (WasmClient, error) {
		var resp clienttypes.QueryClientStateResponse
		err := e.abciQuery(ctx, "/ibc.core.client.v1.Query/ClientState",
			&clienttypes.QueryClientStateRequest{ClientId: e.Cfg.CosmosWasmClientID}, &resp)
		if err != nil {
			return WasmClient{}, err
		}
		if resp.ClientState == nil {
			return WasmClient{}, fmt.Errorf("client %s: no client state", e.Cfg.CosmosWasmClientID)
		}
		var wasm ibcwasmtypes.ClientState
		if err := proto.Unmarshal(resp.ClientState.Value, &wasm); err != nil {
			return WasmClient{}, fmt.Errorf("client %s: not an 08-wasm client: %w", e.Cfg.CosmosWasmClientID, err)
		}
		var state relayerclient.EthereumClientState
		if err := json.Unmarshal(wasm.Data, &state); err != nil {
			return WasmClient{}, fmt.Errorf("client %s: decode ethereum client state: %w", e.Cfg.CosmosWasmClientID, err)
		}
		return WasmClient{Checksum: wasm.Checksum, State: state}, nil
	})
}

// WasmClientStatus is ibc-go's own status of the 08-wasm client ("Active", ...).
func (e *Env) WasmClientStatus(ctx context.Context) (string, error) {
	cctx, cancel := e.Ctx(ctx)
	defer cancel()
	return relayerclient.GetClientStatus(cctx, e.Cosmos, e.Cfg.CosmosWasmClientID)
}

// PacketCommitments lists the sequences with a packet commitment on Cosmos.
func (e *Env) PacketCommitments(ctx context.Context, clientID string) ([]uint64, error) {
	var seqs []uint64
	var key []byte
	for page := 0; page < maxPages; page++ {
		var resp channeltypesv2.QueryPacketCommitmentsResponse
		req := &channeltypesv2.QueryPacketCommitmentsRequest{
			ClientId:   clientID,
			Pagination: &query.PageRequest{Key: key, Limit: pageLimit},
		}
		if err := e.abciQuery(ctx, "/ibc.core.channel.v2.Query/PacketCommitments", req, &resp); err != nil {
			return nil, err
		}
		for _, c := range resp.Commitments {
			seqs = append(seqs, c.Sequence)
		}
		if resp.Pagination == nil || len(resp.Pagination.NextKey) == 0 {
			return seqs, nil
		}
		key = resp.Pagination.NextKey
	}
	return nil, fmt.Errorf("packet commitments of %s: more than %d pages", clientID, maxPages)
}

// PacketReceived reports whether Cosmos holds a receipt for the packet.
func (e *Env) PacketReceived(ctx context.Context, clientID string, sequence uint64) (bool, error) {
	var resp channeltypesv2.QueryPacketReceiptResponse
	err := e.abciQuery(ctx, "/ibc.core.channel.v2.Query/PacketReceipt",
		&channeltypesv2.QueryPacketReceiptRequest{ClientId: clientID, Sequence: sequence}, &resp)
	if err != nil {
		return false, err
	}
	return resp.Received, nil
}

// Denoms lists the transfer module's IBC denoms.
func (e *Env) Denoms(ctx context.Context) ([]transfertypes.Denom, error) {
	var denoms []transfertypes.Denom
	var key []byte
	for page := 0; page < maxPages; page++ {
		var resp transfertypes.QueryDenomsResponse
		req := &transfertypes.QueryDenomsRequest{Pagination: &query.PageRequest{Key: key, Limit: pageLimit}}
		if err := e.abciQuery(ctx, "/ibc.applications.transfer.v1.Query/Denoms", req, &resp); err != nil {
			return nil, err
		}
		denoms = append(denoms, resp.Denoms...)
		if resp.Pagination == nil || len(resp.Pagination.NextKey) == 0 {
			return denoms, nil
		}
		key = resp.Pagination.NextKey
	}
	return nil, fmt.Errorf("denoms: more than %d pages", maxPages)
}

// EscrowAddress is the transfer module's escrow account for a client. The
// chain's EscrowAddress query answers for IBC v1 channels only, so the address
// is derived here the way transfer v2 derives it: GetEscrowAddress with the
// client id in the channel's place.
func (e *Env) EscrowAddress(ctx context.Context, clientID string) (string, error) {
	prefix, err := e.Bech32Prefix(ctx)
	if err != nil {
		return "", err
	}
	addr, err := bech32.ConvertAndEncode(prefix, transfertypes.GetEscrowAddress(TransferPort, clientID))
	if err != nil {
		return "", fmt.Errorf("escrow address of %s/%s: %w", TransferPort, clientID, err)
	}
	return addr, nil
}

// Bech32Prefix is the chain's account address prefix, read once.
func (e *Env) Bech32Prefix(ctx context.Context) (string, error) {
	e.prefixMu.Lock()
	defer e.prefixMu.Unlock()
	if e.prefix != "" {
		return e.prefix, nil
	}
	var resp authtypes.Bech32PrefixResponse
	if err := e.abciQuery(ctx, "/cosmos.auth.v1beta1.Query/Bech32Prefix", &authtypes.Bech32PrefixRequest{}, &resp); err != nil {
		return "", err
	}
	if resp.Bech32Prefix == "" {
		return "", fmt.Errorf("query /cosmos.auth.v1beta1.Query/Bech32Prefix: empty prefix")
	}
	e.prefix = resp.Bech32Prefix
	return e.prefix, nil
}

// SupplyOf is the bank supply of a denom.
func (e *Env) SupplyOf(ctx context.Context, denom string) (*big.Int, error) {
	var resp banktypes.QuerySupplyOfResponse
	if err := e.abciQuery(ctx, "/cosmos.bank.v1beta1.Query/SupplyOf", &banktypes.QuerySupplyOfRequest{Denom: denom}, &resp); err != nil {
		return nil, err
	}
	return resp.Amount.Amount.BigInt(), nil
}

// Balance is an account's bank balance of a denom.
func (e *Env) Balance(ctx context.Context, address, denom string) (*big.Int, error) {
	var resp banktypes.QueryBalanceResponse
	err := e.abciQuery(ctx, "/cosmos.bank.v1beta1.Query/Balance",
		&banktypes.QueryBalanceRequest{Address: address, Denom: denom}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Balance == nil {
		return new(big.Int), nil
	}
	return resp.Balance.Amount.BigInt(), nil
}

// TxSearch pages through a CometBFT tx search, oldest first.
func (e *Env) TxSearch(ctx context.Context, q string) ([]*coretypes.ResultTx, error) {
	var txs []*coretypes.ResultTx
	perPage := pageLimit
	for page := 1; page <= maxPages; page++ {
		p := page
		cctx, cancel := e.Ctx(ctx)
		res, err := e.Cosmos.TxSearch(cctx, q, false, &p, &perPage, "asc")
		cancel()
		if err != nil {
			return nil, fmt.Errorf("tx_search %q: %w", q, err)
		}
		txs = append(txs, res.Txs...)
		if len(txs) >= res.TotalCount || len(res.Txs) == 0 {
			return txs, nil
		}
	}
	return nil, fmt.Errorf("tx_search %q: more than %d pages", q, maxPages)
}

// CosmosBlockTime is a Cosmos block's header time.
func (e *Env) CosmosBlockTime(ctx context.Context, height int64) (time.Time, error) {
	cctx, cancel := e.Ctx(ctx)
	defer cancel()
	h, err := e.Cosmos.Header(cctx, &height)
	if err != nil {
		return time.Time{}, fmt.Errorf("cosmos header %d: %w", height, err)
	}
	return h.Header.Time.UTC(), nil
}

// CosmosRange returns the heights a Cosmos event scan reads this round, from
// its cursor next to the latest height. A zero cursor (first run) reads
// nothing and starts at the latest height. ok is false when there is nothing
// new; newNext is the cursor to store once the range is handled.
func (e *Env) CosmosRange(ctx context.Context, next int64) (from, to, newNext int64, ok bool, err error) {
	st, err := e.CosmosStatus(ctx)
	if err != nil {
		return 0, 0, next, false, err
	}
	// CometBFT indexes a block's txs after it reports the block, so the
	// newest height may not be searchable yet: stop one below it.
	safe := st.LatestHeight - 1
	if next == 0 {
		return 0, 0, safe + 1, false, nil
	}
	if next > safe {
		return 0, 0, next, false, nil
	}
	return next, safe, safe + 1, true, nil
}

// EventAttr returns the first value of an attribute of the first event of a
// type in a tx result.
func EventAttr(tx *coretypes.ResultTx, eventType, key string) (string, bool) {
	for _, ev := range tx.TxResult.Events {
		if ev.Type != eventType {
			continue
		}
		for _, a := range ev.Attributes {
			if a.Key == key {
				return a.Value, true
			}
		}
	}
	return "", false
}
