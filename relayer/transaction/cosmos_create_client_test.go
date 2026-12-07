package transaction

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"relayer/rpcmock"
	"relayer/services"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtbytes "github.com/cometbft/cometbft/libs/bytes"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	errortypes "github.com/cosmos/cosmos-sdk/types/errors"
	txservice "github.com/cosmos/cosmos-sdk/types/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/gogoproto/proto"
	ibcwasmtypes "github.com/cosmos/ibc-go/modules/light-clients/08-wasm/v10/types"
	clienttypes "github.com/cosmos/ibc-go/v10/modules/core/02-client/types"
	clienttypesv2 "github.com/cosmos/ibc-go/v10/modules/core/02-client/v2/types"
)

// Answers to the ClientCreator query: a chain on ibc-go v10.1.0 or later answers it,
// one on v10.0.x does not know the path (baseapp's ErrUnknownRequest).
var (
	creatorQueryAnswered = abci.ResponseQuery{}
	creatorQueryUnknown  = abci.ResponseQuery{
		Code:      errortypes.ErrUnknownRequest.ABCICode(),
		Codespace: errortypes.ErrUnknownRequest.Codespace(),
		Log:       "unknown query path: unknown request",
	}
)

// createClientChain is a stub Cosmos node for CreateWasmClient: it answers the
// account query and the ClientCreator query, accepts every broadcast (or rejects the
// second one, see rejectSecond) and reports it included, with a create_client event
// naming clientID. It keeps the messages of each broadcast transaction, in order.
// The handlers run on the stub server's goroutines, so they report problems with
// t.Errorf and an RPC error, and the counters are read and written under mu.
type createClientChain struct {
	t        *testing.T
	clientID string
	// creatorQuery answers the ClientCreator query; an error is an RPC failure.
	creatorQuery func() (abci.ResponseQuery, error)
	// rejectSecond, when non-zero, is the CheckTx code of the second broadcast.
	rejectSecond uint32

	mu            sync.Mutex
	txs           [][]*codectypes.Any
	creatorProbes int
}

func newCreateClientChain(t *testing.T, clientID string, creatorQuery abci.ResponseQuery) (*createClientChain, services.CosmosEndpoint) {
	t.Helper()
	c := &createClientChain{
		t:            t,
		clientID:     clientID,
		creatorQuery: func() (abci.ResponseQuery, error) { return creatorQuery, nil },
	}
	node := rpcmock.NewCosmosNode(t)
	node.Handle("abci_query", c.query)
	node.Handle("broadcast_tx_sync", c.broadcast)
	node.Handle("tx", c.included)
	return c, services.CosmosEndpoint{Client: node.Client(t)}
}

// broadcasts returns the messages of every transaction broadcast so far.
func (c *createClientChain) broadcasts() [][]*codectypes.Any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]*codectypes.Any(nil), c.txs...)
}

func (c *createClientChain) probes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.creatorProbes
}

// fail reports a stub problem without calling FailNow off the test goroutine.
func (c *createClientChain) fail(format string, args ...any) (any, error) {
	err := fmt.Errorf(format, args...)
	c.t.Errorf("stub chain: %v", err)
	return nil, err
}

func (c *createClientChain) query(params json.RawMessage) (any, error) {
	var named struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(params, &named); err != nil {
		return c.fail("decode abci_query params: %v", err)
	}
	switch named.Path {
	case "/cosmos.auth.v1beta1.Query/Account":
		account, err := codectypes.NewAnyWithValue(&authtypes.BaseAccount{AccountNumber: 7, Sequence: uint64(len(c.broadcasts()))})
		if err != nil {
			return c.fail("pack account: %v", err)
		}
		value, err := proto.Marshal(&authtypes.QueryAccountResponse{Account: account})
		if err != nil {
			return c.fail("marshal account response: %v", err)
		}
		return &coretypes.ResultABCIQuery{Response: abci.ResponseQuery{Value: value}}, nil
	case clientCreatorQueryPath:
		c.mu.Lock()
		c.creatorProbes++
		c.mu.Unlock()
		resp, err := c.creatorQuery()
		if err != nil {
			return nil, err
		}
		return &coretypes.ResultABCIQuery{Response: resp}, nil
	default:
		return c.fail("unexpected abci_query path %q", named.Path)
	}
}

func (c *createClientChain) broadcast(params json.RawMessage) (any, error) {
	var named struct {
		Tx string `json:"tx"`
	}
	if err := json.Unmarshal(params, &named); err != nil {
		return c.fail("decode broadcast params: %v", err)
	}
	txBytes, err := base64.StdEncoding.DecodeString(named.Tx)
	if err != nil {
		return c.fail("decode broadcast tx bytes: %v", err)
	}
	var raw txservice.TxRaw
	if err := proto.Unmarshal(txBytes, &raw); err != nil {
		return c.fail("decode TxRaw: %v", err)
	}
	var body txservice.TxBody
	if err := proto.Unmarshal(raw.BodyBytes, &body); err != nil {
		return c.fail("decode TxBody: %v", err)
	}
	c.mu.Lock()
	c.txs = append(c.txs, body.Messages)
	n := len(c.txs)
	c.mu.Unlock()
	if n == 2 && c.rejectSecond != 0 {
		return &coretypes.ResultBroadcastTx{Code: c.rejectSecond, Codespace: "sdk", Log: "rejected by the stub chain"}, nil
	}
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
	signer, err := cosmosSignerBech32((&secp256k1.PrivKey{Key: keyBytes}).PubKey())
	if err != nil {
		t.Fatalf("signer address: %v", err)
	}

	// create runs CreateWasmClient against chain and returns the messages of the
	// transaction after MsgCreateClient, checking the create transaction on the way.
	create := func(t *testing.T, chain *createClientChain, endpoint services.CosmosEndpoint) []*codectypes.Any {
		t.Helper()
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
			t.Fatalf("broadcast %d transactions, want 2 (create, then register)", len(txs))
		}
		if len(txs[0]) != 1 {
			t.Fatalf("create transaction carries %d messages, want 1", len(txs[0]))
		}
		unpackMsg(t, txs[0][0], &clienttypes.MsgCreateClient{})
		if probes := chain.probes(); probes != 1 {
			t.Fatalf("ClientCreator queried %d times, want once", probes)
		}
		return txs[1]
	}
	checkRegister := func(t *testing.T, got *codectypes.Any) {
		t.Helper()
		var register clienttypesv2.MsgRegisterCounterparty
		unpackMsg(t, got, &register)
		if register.ClientId != clientID || register.CounterpartyClientId != "client-0" || register.Signer != signer {
			t.Fatalf("register = {client %q, counterparty %q, signer %q}, want {%q, %q, %q}",
				register.ClientId, register.CounterpartyClientId, register.Signer, clientID, "client-0", signer)
		}
		if len(register.CounterpartyMerklePrefix) != 1 || len(register.CounterpartyMerklePrefix[0]) != 0 {
			t.Fatalf("counterparty merkle prefix = %q, want one empty element", register.CounterpartyMerklePrefix)
		}
	}

	t.Run("ibc-go v10.1+: registration and creator delete share one transaction", func(t *testing.T) {
		chain, endpoint := newCreateClientChain(t, clientID, creatorQueryAnswered)
		second := create(t, chain, endpoint)
		if len(second) != 2 {
			t.Fatalf("second transaction carries %d messages, want 2 (register, then delete creator)", len(second))
		}
		checkRegister(t, second[0])
		// Registering needs the creator, so the delete must come second.
		var drop clienttypes.MsgDeleteClientCreator
		unpackMsg(t, second[1], &drop)
		if drop.ClientId != clientID || drop.Signer != signer {
			t.Fatalf("delete creator = {client %q, signer %q}, want {%q, %q}", drop.ClientId, drop.Signer, clientID, signer)
		}
	})

	t.Run("ibc-go v10.0: registration alone, which deletes the creator there", func(t *testing.T) {
		// v10.0 does not know MsgDeleteClientCreator and would refuse the whole
		// transaction, registration included.
		chain, endpoint := newCreateClientChain(t, clientID, creatorQueryUnknown)
		second := create(t, chain, endpoint)
		if len(second) != 1 {
			t.Fatalf("second transaction carries %d messages, want MsgRegisterCounterparty alone", len(second))
		}
		checkRegister(t, second[0])
	})

	t.Run("a ClientCreator query that fails stops before MsgCreateClient", func(t *testing.T) {
		for name, answer := range map[string]func() (abci.ResponseQuery, error){
			"refused": func() (abci.ResponseQuery, error) {
				return abci.ResponseQuery{Code: 1, Codespace: "sdk", Log: "internal"}, nil
			},
			"rpc error": func() (abci.ResponseQuery, error) { return abci.ResponseQuery{}, errors.New("node is down") },
		} {
			t.Run(name, func(t *testing.T) {
				chain, endpoint := newCreateClientChain(t, clientID, creatorQueryAnswered)
				chain.creatorQuery = answer
				clientState, consensusState := testWasmClient()
				_, err := (&Handler{}).CreateWasmClient(context.Background(), endpoint, clientState, consensusState, "client-0")
				if err == nil || !strings.Contains(err.Error(), clientCreatorQueryPath) {
					t.Fatalf("err = %v, want a failed %s query", err, clientCreatorQueryPath)
				}
				if txs := chain.broadcasts(); len(txs) != 0 {
					t.Fatalf("broadcast %d transaction(s) after a failed probe, want none", len(txs))
				}
			})
		}
	})

	t.Run("no counterparty keeps the creator for a later registration", func(t *testing.T) {
		chain, endpoint := newCreateClientChain(t, clientID, creatorQueryAnswered)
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

	t.Run("a failed registration says how to finish the created client", func(t *testing.T) {
		chain, endpoint := newCreateClientChain(t, clientID, creatorQueryAnswered)
		chain.rejectSecond = 13
		clientState, consensusState := testWasmClient()

		_, err := (&Handler{}).CreateWasmClient(context.Background(), endpoint, clientState, consensusState, "client-0")
		if err == nil {
			t.Fatal("CreateWasmClient succeeded although the registration was rejected")
		}
		for _, want := range []string{
			"MsgRegisterCounterparty + MsgDeleteClientCreator",
			"client 08-wasm-3 exists on chain",
			"do not re-run create-clients-cosmos",
			`tx ibc client add-counterparty 08-wasm-3 client-0 ""`,
			"tx ibc client delete-client-creator 08-wasm-3",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
	})
}

func TestClassifyClientCreatorQuery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		resp       abci.ResponseQuery
		wantDelete bool
		wantErr    bool
	}{
		{name: "answered: ibc-go v10.1 or later", resp: creatorQueryAnswered, wantDelete: true},
		{name: "unknown query path: ibc-go v10.0", resp: creatorQueryUnknown},
		{name: "another sdk error", resp: abci.ResponseQuery{Code: 1, Codespace: "sdk"}, wantErr: true},
		{name: "code 6 of another codespace", resp: abci.ResponseQuery{Code: 6, Codespace: "ibc"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotDelete, err := classifyClientCreatorQuery(tc.resp)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %t", err, tc.wantErr)
			}
			if gotDelete != tc.wantDelete {
				t.Fatalf("delete creator = %t, want %t", gotDelete, tc.wantDelete)
			}
		})
	}
}

func TestFinishRegistrationCommands(t *testing.T) {
	if got, want := finishRegistrationCommands("08-wasm-3", "client-0", true),
		`tx ibc client add-counterparty 08-wasm-3 client-0 "", then tx ibc client delete-client-creator 08-wasm-3`; got != want {
		t.Errorf("ibc-go v10.1+: got %q, want %q", got, want)
	}
	// v10.0 has no delete-client-creator: the registration deletes the creator.
	if got := finishRegistrationCommands("08-wasm-3", "client-0", false); strings.Contains(got, "delete-client-creator") ||
		!strings.HasPrefix(got, `tx ibc client add-counterparty 08-wasm-3 client-0 ""`) {
		t.Errorf("ibc-go v10.0: got %q, want add-counterparty alone", got)
	}
}
