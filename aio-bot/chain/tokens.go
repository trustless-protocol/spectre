package chain

import (
	"context"
	"fmt"
	"sort"
	"strings"

	contractICS20Transfer "relayer/bindings/ICS20Transfer"

	transfertypes "github.com/cosmos/ibc-go/v10/modules/apps/transfer/types"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Token homes.
const (
	HomeEthereum = "ethereum"
	HomeCosmos   = "cosmos"
)

// Token is one token bridged over this relay path.
type Token struct {
	Home string
	Name string // base denom (an ERC20 address for an ETH-native token)
	// ERC20 is the token escrowed on ETH (ETH-native) or the IBCERC20 minted
	// on ETH (Cosmos-native).
	ERC20 common.Address
	// CosmosDenom is the ibc/ voucher minted on Cosmos (ETH-native) or the
	// denom escrowed on Cosmos (Cosmos-native).
	CosmosDenom string
}

type tokenEntry struct {
	Address string `json:"address"`
	Path    string `json:"path"`
}

type tokenState struct {
	EthNext uint64       `json:"eth_next"`
	ICS20   string       `json:"ics20"`
	Minted  []tokenEntry `json:"minted"` // IBCERC20ContractCreated for this path
}

const tokenStoreKey = "_tokens"

// Tokens lists the tokens bridged over this relay path, once per round:
// Cosmos-native ones from ICS20's IBCERC20ContractCreated logs, ETH-native ones
// from the Cosmos transfer module's denoms.
func (e *Env) Tokens(ctx context.Context) ([]Token, error) {
	return e.tokens.get(e.Round(), func() ([]Token, error) { return e.discoverTokens(ctx) })
}

func (e *Env) discoverTokens(ctx context.Context) ([]Token, error) {
	contracts, err := e.Contracts(ctx)
	if err != nil {
		return nil, err
	}
	cosmosNative, err := e.cosmosNativeTokens(ctx, contracts.ICS20)
	if err != nil {
		return nil, err
	}
	ethNative, err := e.ethNativeTokens(ctx)
	if err != nil {
		return nil, err
	}
	tokens := append(ethNative, cosmosNative...)
	sort.Slice(tokens, func(i, j int) bool {
		if tokens[i].Home != tokens[j].Home {
			return tokens[i].Home < tokens[j].Home
		}
		return tokens[i].Name < tokens[j].Name
	})
	return tokens, nil
}

func (e *Env) cosmosNativeTokens(ctx context.Context, ics20 common.Address) ([]Token, error) {
	e.tokenMu.Lock()
	defer e.tokenMu.Unlock()

	var st tokenState
	if _, err := e.Store.Load(tokenStoreKey, &st); err != nil {
		return nil, err
	}
	if st.ICS20 != ics20.Hex() {
		// A new ICS20 contract: its history starts over.
		st = tokenState{ICS20: ics20.Hex()}
	}
	filterer, err := contractICS20Transfer.NewContractICS20TransferFilterer(ics20, e.ETH)
	if err != nil {
		return nil, fmt.Errorf("bind ics20: %w", err)
	}
	ics20ABI, err := contractICS20Transfer.ContractICS20TransferMetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("ics20 abi: %w", err)
	}
	q := ethereum.FilterQuery{
		Addresses: []common.Address{ics20},
		Topics:    [][]common.Hash{{ics20ABI.Events["IBCERC20ContractCreated"].ID}},
	}
	var logs []types.Log
	var next uint64
	if e.Cfg.RouterDeployBlock == 0 {
		logs, next, err = e.ScanLogs(ctx, st.EthNext, q, historyBlocksPerRound)
	} else {
		logs, next, err = e.ScanLogsFrom(ctx, st.EthNext, e.Cfg.RouterDeployBlock, q, historyBlocksPerRound)
	}
	if err != nil {
		return nil, fmt.Errorf("scan IBCERC20ContractCreated: %w", err)
	}
	prefix := TransferPort + "/" + e.Cfg.ICS26ClientID + "/"
	for _, l := range logs {
		ev, err := filterer.ParseIBCERC20ContractCreated(l)
		if err != nil {
			return nil, fmt.Errorf("parse IBCERC20ContractCreated in tx %s: %w", l.TxHash.Hex(), err)
		}
		if strings.HasPrefix(ev.FullDenomPath, prefix) {
			st.Minted = appendToken(st.Minted, tokenEntry{Address: ev.ContractAddress.Hex(), Path: ev.FullDenomPath})
		}
	}
	st.EthNext = next
	if err := e.Store.Save(tokenStoreKey, st); err != nil {
		return nil, err
	}

	tokens := make([]Token, 0, len(st.Minted))
	for _, m := range st.Minted {
		rest := strings.TrimPrefix(m.Path, prefix)
		tokens = append(tokens, Token{
			Home:        HomeCosmos,
			Name:        rest,
			ERC20:       common.HexToAddress(m.Address),
			CosmosDenom: transfertypes.ExtractDenomFromPath(rest).IBCDenom(),
		})
	}
	return tokens, nil
}

func appendToken(list []tokenEntry, t tokenEntry) []tokenEntry {
	for _, have := range list {
		if have.Address == t.Address {
			return list
		}
	}
	return append(list, t)
}

// ethNativeTokens are the Cosmos vouchers whose single hop is this path's
// client: tokens escrowed on ETH.
func (e *Env) ethNativeTokens(ctx context.Context) ([]Token, error) {
	denoms, err := e.Denoms(ctx)
	if err != nil {
		return nil, err
	}
	var tokens []Token
	for _, d := range denoms {
		if len(d.Trace) != 1 || d.Trace[0].PortId != TransferPort || d.Trace[0].ChannelId != e.Cfg.CosmosWasmClientID {
			continue
		}
		if !common.IsHexAddress(d.Base) {
			continue
		}
		tokens = append(tokens, Token{
			Home:        HomeEthereum,
			Name:        d.Base,
			ERC20:       common.HexToAddress(d.Base),
			CosmosDenom: d.IBCDenom(),
		})
	}
	return tokens, nil
}
