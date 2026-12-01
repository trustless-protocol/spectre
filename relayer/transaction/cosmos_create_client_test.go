package transaction

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"sync"
	"testing"

	"relayer/rpcmock"
	"relayer/services"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtbytes "github.com/cometbft/cometbft/libs/bytes"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	txservice "github.com/cosmos/cosmos-sdk/types/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/gogoproto/proto"
	ibcwasmtypes "github.com/cosmos/ibc-go/modules/light-clients/08-wasm/v10/types"
	clienttypes "github.com/cosmos/ibc-go/v10/modules/core/02-client/types"
	clienttypesv2 "github.com/cosmos/ibc-go/v10/modules/core/02-client/v2/types"
)

// createClientChain is a stub Cosmos node for CreateWasmClient: it answers the
// account query, accepts every broadcast and reports it included, with a
// create_client event naming clientID. It keeps the messages of each broadcast
// transaction, in order. The handlers run on the stub server's goroutines, so
// txs is read and written under mu.
type createClientChain struct {
	t        *testing.T
	clientID string

	mu  sync.Mutex
	txs [][]*codectypes.Any
}

// broadcasts returns the messages of every transaction broadcast so far.
func (c *createClientChain) broadcasts() [][]*codectypes.Any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]*codectypes.Any(nil), c.txs...)
}

func newCreateClientChain(t *testing.T, clientID string) (*createClientChain, services.CosmosEndpoint) {
	t.Helper()
	c := &createClientChain{t: t, clientID: clientID}
	node := rpcmock.NewCosmosNode(t)
	node.Handle("abci_query", c.account)
	node.Handle("broadcast_tx_sync", c.broadcast)
	node.Handle("tx", c.included)
	return c, services.CosmosEndpoint{Client: node.Client(t)}
}

func (c *createClientChain) account(json.RawMessage) (any, error) {
	account, err := codectypes.NewAnyWithValue(&authtypes.BaseAccount{AccountNumber: 7, Sequence: uint64(len(c.broadcasts()))})
	if err != nil {
		c.t.Fatalf("pack account: %v", err)
	}
	value, err := proto.Marshal(&authtypes.QueryAccountResponse{Account: account})
	if err != nil {
		c.t.Fatalf("marshal account response: %v", err)
	}
	return &coretypes.ResultABCIQuery{Response: abci.ResponseQuery{Value: value}}, nil
}

func (c *createClientChain) broadcast(params json.RawMessage) (any, error) {
	var named struct {
		Tx string `json:"tx"`
	}
	if err := json.Unmarshal(params, &named); err != nil {
		c.t.Fatalf("decode broadcast params: %v", err)
	}
	txBytes, err := base64.StdEncoding.DecodeString(named.Tx)
	if err != nil {
		c.t.Fatalf("decode broadcast tx bytes: %v", err)
	}
	var raw txservice.TxRaw
	if err := proto.Unmarshal(txBytes, &raw); err != nil {
		c.t.Fatalf("decode TxRaw: %v", err)
	}
	var body txservice.TxBody
	if err := proto.Unmarshal(raw.BodyBytes, &body); err != nil {
		c.t.Fatalf("decode TxBody: %v", err)
	}
	c.mu.Lock()
	c.txs = append(c.txs, body.Messages)
	n := len(c.txs)
	c.mu.Unlock()
	return &coretypes.ResultBroadcastTx{Hash: cmtbytes.HexBytes(testCosmosTxHash(n))}, nil
}

func (c *createClientChain) included(json.RawMessage) (any, error) {
	return &coretypes.ResultTx{
		Hash:   cmtbytes.HexBytes(testCosmosTxHash(len(c.broadcasts()))),
		Height: 1,
		TxResult: abci.ExecTxResult{Events: []abci.Event{{
			Type:       clienttypes.EventTypeCreateClient,
			Attributes: []abci.EventAttribute{{Key: clienttypes.AttributeKeyClientID, Value: c.clientID}},
		}}},
	}, nil
}

// unpackMsg checks that a broadcast message has msg's type and decodes it into msg.
func unpackMsg(t *testing.T, got *codectypes.Any, msg proto.Message) {
	t.Helper()
	if want := "/" + proto.MessageName(msg); got.TypeUrl != want {
		t.Fatalf("message type = %s, want %s", got.TypeUrl, want)
	}
	if err := proto.Unmarshal(got.Value, msg); err != nil {
		t.Fatalf("decode %s: %v", got.TypeUrl, err)
	}
}

func testWasmClient() (*ibcwasmtypes.ClientState, *ibcwasmtypes.ConsensusState) {
	return &ibcwasmtypes.ClientState{
			Data:         []byte("{}"),
			Checksum:     make([]byte, 32),
			LatestHeight: clienttypes.NewHeight(0, 1),
		},
		&ibcwasmtypes.ConsensusState{Data: []byte("{}")}
}

// TestCreateWasmClient_DeletesClientCreator is the regression for #613 11.1: the
// key that creates a client must not stay its creator, which may change the
// client's allowed_relayers and so refuse every relayer's update.
func TestCreateWasmClient_DeletesClientCreator(t *testing.T) {
	const clientID = "08-wasm-3"

	configureCosmosOOGTest(t)
	keyBytes, err := hex.DecodeString(testCosmosPrivKeyHex)
	if err != nil {
		t.Fatalf("decode test key: %v", err)
	}
	signer, err := cosmosSignerBech32(secp256k1.PrivKey{Key: keyBytes})
	if err != nil {
		t.Fatalf("signer address: %v", err)
	}

	t.Run("registration and creator delete share one transaction", func(t *testing.T) {
		chain, endpoint := newCreateClientChain(t, clientID)
		clientState, consensusState := testWasmClient()

		got, err := (&Handler{}).CreateWasmClient(context.Background(), endpoint, clientState, consensusState, "client-0")
		if err != nil {
			t.Fatalf("CreateWasmClient: %v", err)
		}
		if got != clientID {
			t.Fatalf("client id = %q, want %q", got, clientID)
		}
		txs := chain.broadcasts()
		if len(txs) != 2 {
			t.Fatalf("broadcast %d transactions, want 2 (create, then register + delete creator)", len(txs))
		}
		if len(txs[0]) != 1 {
			t.Fatalf("create transaction carries %d messages, want 1", len(txs[0]))
		}
		unpackMsg(t, txs[0][0], &clienttypes.MsgCreateClient{})

		second := txs[1]
		if len(second) != 2 {
			t.Fatalf("second transaction carries %d messages, want 2 (register, then delete creator)", len(second))
		}
		var register clienttypesv2.MsgRegisterCounterparty
		unpackMsg(t, second[0], &register)
		if register.ClientId != clientID || register.CounterpartyClientId != "client-0" || register.Signer != signer {
			t.Fatalf("register = {client %q, counterparty %q, signer %q}, want {%q, %q, %q}",
				register.ClientId, register.CounterpartyClientId, register.Signer, clientID, "client-0", signer)
		}
		if len(register.CounterpartyMerklePrefix) != 1 || len(register.CounterpartyMerklePrefix[0]) != 0 {
			t.Fatalf("counterparty merkle prefix = %q, want one empty element", register.CounterpartyMerklePrefix)
		}
		// Registering needs the creator, so the delete must come second.
		var drop clienttypes.MsgDeleteClientCreator
		unpackMsg(t, second[1], &drop)
		if drop.ClientId != clientID || drop.Signer != signer {
			t.Fatalf("delete creator = {client %q, signer %q}, want {%q, %q}", drop.ClientId, drop.Signer, clientID, signer)
		}
	})

	t.Run("no counterparty keeps the creator for a later registration", func(t *testing.T) {
		chain, endpoint := newCreateClientChain(t, clientID)
		clientState, consensusState := testWasmClient()

		got, err := (&Handler{}).CreateWasmClient(context.Background(), endpoint, clientState, consensusState, "")
		if err != nil {
			t.Fatalf("CreateWasmClient: %v", err)
		}
		if got != clientID {
			t.Fatalf("client id = %q, want %q", got, clientID)
		}
		// Only the creator can register the counterparty, so nothing but the create
		// may be sent: deleting the creator now would leave the client unusable.
		txs := chain.broadcasts()
		if len(txs) != 1 || len(txs[0]) != 1 {
			t.Fatalf("broadcast %d transaction(s), want one with MsgCreateClient alone", len(txs))
		}
		unpackMsg(t, txs[0][0], &clienttypes.MsgCreateClient{})
	})
}
