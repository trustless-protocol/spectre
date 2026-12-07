package transaction

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"relayer/keys"
)

func testTransactions(chainID *big.Int) map[string]*types.Transaction {
	to := common.Address{0x1}
	return map[string]*types.Transaction{
		"legacy": types.NewTx(&types.LegacyTx{
			Nonce: 7, GasPrice: big.NewInt(2_000_000_000), Gas: 21_000, To: &to, Value: big.NewInt(0),
		}),
		"dynamic fee": types.NewTx(&types.DynamicFeeTx{
			ChainID: chainID, Nonce: 8, GasTipCap: big.NewInt(1_000_000_000), GasFeeCap: big.NewInt(3_000_000_000),
			Gas: 90_000, To: &to, Value: big.NewInt(0), Data: []byte{0xde, 0xad},
		}),
	}
}

func rawTx(t *testing.T, tx *types.Transaction) []byte {
	t.Helper()
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal transaction: %v", err)
	}
	return raw
}

// The send path used to build its transactor from the raw key
// (bind.NewKeyedTransactorWithChainID). It now asks the signer. For a key held in
// the process the bytes that go to the chain must not have changed.
func TestEnvSigner_SignsEthereumTransactionsAsTheKeyedTransactorDid(t *testing.T) {
	t.Setenv("ETH_PRIVATE_KEY", testCosmosPrivKeyHex)
	key, err := keys.RestoreKey(testCosmosPrivKeyHex)
	if err != nil {
		t.Fatalf("RestoreKey: %v", err)
	}
	chainID := big.NewInt(31337)

	signer, err := NewEnvSigner().Eth()
	if err != nil {
		t.Fatalf("Eth: %v", err)
	}
	if want := crypto.PubkeyToAddress(key.PublicKey); signer.Address() != want {
		t.Fatalf("Address = %s, want %s", signer.Address().Hex(), want.Hex())
	}

	keyed, err := bind.NewKeyedTransactorWithChainID(key, chainID)
	if err != nil {
		t.Fatalf("keyed transactor: %v", err)
	}
	for name, tx := range testTransactions(chainID) {
		want, err := keyed.Signer(keyed.From, tx)
		if err != nil {
			t.Fatalf("%s: keyed transactor: %v", name, err)
		}
		got, err := signEthTx(signer, chainID, tx)
		if err != nil {
			t.Fatalf("%s: signEthTx: %v", name, err)
		}
		if !bytes.Equal(rawTx(t, got), rawTx(t, want)) {
			t.Errorf("%s: the signer and the keyed transactor signed different bytes", name)
		}
	}
}

func TestEnvSigner_SignsCosmosBytesAsTheKeyDid(t *testing.T) {
	t.Setenv("COSMOS_PRIVATE_KEY", "0x"+testCosmosPrivKeyHex)
	keyBytes, err := hex.DecodeString(testCosmosPrivKeyHex)
	if err != nil {
		t.Fatalf("decode key: %v", err)
	}
	key := secp256k1.PrivKey{Key: keyBytes}

	signer, err := NewEnvSigner().Cosmos()
	if err != nil {
		t.Fatalf("Cosmos: %v", err)
	}
	if !signer.PubKey().Equals(key.PubKey()) {
		t.Fatal("the signer's public key is not the key's")
	}

	signBytes := []byte("sign bytes of one transaction")
	got, err := signer.Sign(signBytes)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	want, err := key.Sign(signBytes)
	if err != nil {
		t.Fatalf("key.Sign: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Error("the signer and the key produced different signatures")
	}
	if !key.PubKey().VerifySignature(signBytes, got) {
		t.Error("the signature does not verify under the key's public key")
	}
}

// The env source parses each key once and keeps what it parsed: a variable that
// changes after the first read does not change who the process signs as.
func TestEnvSigner_ReadsEachKeyOnce(t *testing.T) {
	t.Setenv("ETH_PRIVATE_KEY", testCosmosPrivKeyHex)
	t.Setenv("COSMOS_PRIVATE_KEY", testCosmosPrivKeyHex)
	source := NewEnvSigner()
	eth, err := source.Eth()
	if err != nil {
		t.Fatalf("Eth: %v", err)
	}
	cosmos, err := source.Cosmos()
	if err != nil {
		t.Fatalf("Cosmos: %v", err)
	}

	t.Setenv("ETH_PRIVATE_KEY", "")
	t.Setenv("COSMOS_PRIVATE_KEY", "")
	ethAgain, err := source.Eth()
	if err != nil || ethAgain.Address() != eth.Address() {
		t.Fatalf("second Eth() = %v, %v; want the first signer", ethAgain, err)
	}
	cosmosAgain, err := source.Cosmos()
	if err != nil || !cosmosAgain.PubKey().Equals(cosmos.PubKey()) {
		t.Fatalf("second Cosmos() = %v, %v; want the first signer", cosmosAgain, err)
	}
}

func TestEnvSigner_ReportsAMissingOrUnreadableKey(t *testing.T) {
	for name, tc := range map[string]struct{ eth, cosmos, wantEth, wantCosmos string }{
		"unset":      {"", "", "ETH_PRIVATE_KEY environment variable is required", "COSMOS_PRIVATE_KEY environment variable is required"},
		"unreadable": {"not-hex", "not-hex", "failed to restore ETH private key", "failed to decode COSMOS_PRIVATE_KEY"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ETH_PRIVATE_KEY", tc.eth)
			t.Setenv("COSMOS_PRIVATE_KEY", tc.cosmos)
			source := NewEnvSigner()
			if signer, err := source.Eth(); err == nil || signer != nil || !strings.Contains(err.Error(), tc.wantEth) {
				t.Errorf("Eth() = %v, %v; want an error naming %q", signer, err, tc.wantEth)
			}
			if signer, err := source.Cosmos(); err == nil || signer != nil || !strings.Contains(err.Error(), tc.wantCosmos) {
				t.Errorf("Cosmos() = %v, %v; want an error naming %q", signer, err, tc.wantCosmos)
			}
		})
	}
}

func TestNewCosmosKeySigner_KeepsItsOwnCopyOfTheKey(t *testing.T) {
	keyBytes, err := hex.DecodeString(testCosmosPrivKeyHex)
	if err != nil {
		t.Fatalf("decode key: %v", err)
	}
	signer := NewCosmosKeySigner(keyBytes)
	before := signer.PubKey()
	keyBytes[0] ^= 0xff
	if !signer.PubKey().Equals(before) {
		t.Fatal("changing the caller's slice changed the signer's key")
	}
}

// remoteStyleSigner signs like a signer in front of a remote key: it answers for
// one address, and what it returns is decided by the other end.
type remoteStyleSigner struct {
	address common.Address
	sign    func(chainID *big.Int, tx *types.Transaction) (*types.Transaction, error)
}

func (s remoteStyleSigner) Address() common.Address { return s.address }

func (s remoteStyleSigner) SignTx(chainID *big.Int, tx *types.Transaction) (*types.Transaction, error) {
	return s.sign(chainID, tx)
}

func signWith(key *ecdsa.PrivateKey) func(*big.Int, *types.Transaction) (*types.Transaction, error) {
	return func(chainID *big.Int, tx *types.Transaction) (*types.Transaction, error) {
		return types.SignTx(tx, types.LatestSignerForChainID(chainID), key)
	}
}

// What a signer returns is checked before it is sent. A key in this process
// cannot fail these checks; a misconfigured remote one can.
func TestSignEthTx_RefusesWhatItsSignerShouldNotHaveReturned(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	otherKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	address := crypto.PubkeyToAddress(key.PublicKey)
	chainID := big.NewInt(31337)
	failure := errors.New("kms unavailable")

	for name, tc := range map[string]struct {
		sign func(*big.Int, *types.Transaction) (*types.Transaction, error)
		want string
	}{
		"signed by another key": {signWith(otherKey), "not by its own address " + address.Hex()},
		"signed for another chain": {
			func(_ *big.Int, tx *types.Transaction) (*types.Transaction, error) {
				return signWith(key)(big.NewInt(1), tx)
			},
			"not validly signed for chain id 31337",
		},
		"another transaction": {
			func(chainID *big.Int, tx *types.Transaction) (*types.Transaction, error) {
				to := common.Address{0x2}
				other := types.NewTx(&types.LegacyTx{Nonce: tx.Nonce() + 1, GasPrice: tx.GasPrice(), Gas: tx.Gas(), To: &to})
				return signWith(key)(chainID, other)
			},
			"a different transaction",
		},
		"unsigned": {
			func(_ *big.Int, tx *types.Transaction) (*types.Transaction, error) { return tx, nil },
			"not validly signed for chain id 31337",
		},
		"nothing": {
			func(*big.Int, *types.Transaction) (*types.Transaction, error) { return nil, nil },
			"returned no transaction",
		},
		"its own error": {
			func(*big.Int, *types.Transaction) (*types.Transaction, error) { return nil, failure },
			failure.Error(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			signer := remoteStyleSigner{address: address, sign: tc.sign}
			signed, err := signEthTx(signer, chainID, testTransactions(chainID)["legacy"])
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			if signed != nil {
				t.Fatal("a refused transaction was returned")
			}
		})
	}

	t.Run("its own error is kept for errors.Is", func(t *testing.T) {
		signer := remoteStyleSigner{address: address, sign: func(*big.Int, *types.Transaction) (*types.Transaction, error) {
			return nil, failure
		}}
		if _, err := signEthTx(signer, chainID, testTransactions(chainID)["legacy"]); !errors.Is(err, failure) {
			t.Fatalf("err = %v, want the signer's own", err)
		}
	})

	t.Run("a correct signature passes", func(t *testing.T) {
		signer := remoteStyleSigner{address: address, sign: signWith(key)}
		for name, tx := range testTransactions(chainID) {
			signed, err := signEthTx(signer, chainID, tx)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if from, _ := types.Sender(types.LatestSignerForChainID(chainID), signed); from != address {
				t.Fatalf("%s: signed by %s, want %s", name, from.Hex(), address.Hex())
			}
		}
	})
}

// The send path works with a signer that has no key to give, and sends nothing
// when that signer answers for the wrong account.
func TestSendPath_UsesASignerThatNeverReleasesItsKey(t *testing.T) {
	t.Run("signs and sends", func(t *testing.T) {
		f := newFeeCapFixture(t)
		signer := remoteStyleSigner{address: f.from, sign: signWith(f.key)}
		if err := f.sendAs(t, &Handler{}, signer); err != nil {
			t.Fatalf("send: %v", err)
		}
		sent := f.node.sentTransactions()
		if len(sent) != 1 {
			t.Fatalf("sent %d transaction(s), want 1", len(sent))
		}
		from, err := types.Sender(types.LatestSignerForChainID(sent[0].ChainId()), sent[0])
		if err != nil || from != f.from {
			t.Fatalf("sent transaction is from %s (%v), want %s", from.Hex(), err, f.from.Hex())
		}
	})

	t.Run("a signature from another account is not sent", func(t *testing.T) {
		f := newFeeCapFixture(t)
		otherKey, err := crypto.GenerateKey()
		if err != nil {
			t.Fatalf("generate key: %v", err)
		}
		signer := remoteStyleSigner{address: f.from, sign: signWith(otherKey)}
		err = f.sendAs(t, &Handler{}, signer)
		if err == nil || !strings.Contains(err.Error(), "not by its own address") {
			t.Fatalf("err = %v, want the signer mismatch", err)
		}
		if sent := f.node.sentTransactions(); len(sent) != 0 {
			t.Fatalf("sent %d transaction(s) signed by the wrong account", len(sent))
		}
	})
}

// remoteStyleCosmosSigner is the Cosmos counterpart: it answers for one public
// key, and the signature is decided by the other end.
type remoteStyleCosmosSigner struct {
	pubKey cryptotypes.PubKey
	sign   func(signBytes []byte) ([]byte, error)
}

func (s remoteStyleCosmosSigner) PubKey() cryptotypes.PubKey { return s.pubKey }

func (s remoteStyleCosmosSigner) Sign(signBytes []byte) ([]byte, error) { return s.sign(signBytes) }

// signerSource hands out whatever it holds, with no error: what a source that
// was never configured does.
type signerSource struct {
	eth    EthSigner
	cosmos CosmosSigner
}

func (s signerSource) Eth() (EthSigner, error)       { return s.eth, nil }
func (s signerSource) Cosmos() (CosmosSigner, error) { return s.cosmos, nil }

func testCosmosKeys(t *testing.T) (key, otherKey *secp256k1.PrivKey) {
	t.Helper()
	keyBytes, err := hex.DecodeString(testCosmosPrivKeyHex)
	if err != nil {
		t.Fatalf("decode key: %v", err)
	}
	return &secp256k1.PrivKey{Key: keyBytes}, secp256k1.GenPrivKey()
}

// The Cosmos mirror of signEthTx: a signature is checked under the signer's own
// public key before a transaction is built around it.
func TestSignCosmos_ChecksTheSignatureUnderTheSignersOwnKey(t *testing.T) {
	key, otherKey := testCosmosKeys(t)
	signBytes := []byte("sign bytes of one transaction")
	failure := errors.New("kms unavailable")

	t.Run("a correct signature passes unchanged", func(t *testing.T) {
		got, err := signCosmos(remoteStyleCosmosSigner{pubKey: key.PubKey(), sign: key.Sign}, signBytes)
		if err != nil {
			t.Fatalf("signCosmos: %v", err)
		}
		want, err := key.Sign(signBytes)
		if err != nil {
			t.Fatalf("key.Sign: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("the signature was changed on its way through")
		}
	})

	for name, sign := range map[string]func([]byte) ([]byte, error){
		"signed by another key": otherKey.Sign,
		"over other bytes":      func([]byte) ([]byte, error) { return key.Sign([]byte("another transaction")) },
		"not a signature":       func([]byte) ([]byte, error) { return []byte{0x01, 0x02}, nil },
		"nothing":               func([]byte) ([]byte, error) { return nil, nil },
	} {
		t.Run(name, func(t *testing.T) {
			signature, err := signCosmos(remoteStyleCosmosSigner{pubKey: key.PubKey(), sign: sign}, signBytes)
			if err == nil || !strings.Contains(err.Error(), "does not verify under its own public key") {
				t.Fatalf("err = %v, want the verification failure", err)
			}
			if signature != nil {
				t.Fatal("a refused signature was returned")
			}
		})
	}

	t.Run("the signer's own error is kept", func(t *testing.T) {
		signer := remoteStyleCosmosSigner{pubKey: key.PubKey(), sign: func([]byte) ([]byte, error) { return nil, failure }}
		if _, err := signCosmos(signer, signBytes); !errors.Is(err, failure) {
			t.Fatalf("err = %v, want the signer's own", err)
		}
	})
}

// A source that returns no signer and no error is an error at the seam, not a nil
// pointer at the first send.
func TestHandler_RefusesASignerSourceThatReturnsNoSigner(t *testing.T) {
	key, _ := testCosmosKeys(t)
	t.Setenv("ETH_PRIVATE_KEY", "")
	t.Setenv("COSMOS_PRIVATE_KEY", "")

	h := &Handler{}
	h.SetSigner(signerSource{})
	if _, err := h.EthSignerAddress(); err == nil || !strings.Contains(err.Error(), "returned no ETH signer") {
		t.Errorf("EthSignerAddress: err = %v, want the missing signer", err)
	}
	if _, err := h.CosmosSignerAddress(); err == nil || !strings.Contains(err.Error(), "returned no Cosmos signer") {
		t.Errorf("CosmosSignerAddress: err = %v, want the missing signer", err)
	}
	if err := h.ValidateKeys(); err == nil {
		t.Error("ValidateKeys accepted a source with no signers")
	}

	noPubKey := &Handler{}
	noPubKey.SetSigner(signerSource{cosmos: remoteStyleCosmosSigner{sign: key.Sign}})
	if _, err := noPubKey.CosmosSignerAddress(); err == nil || !strings.Contains(err.Error(), "has no public key") {
		t.Errorf("CosmosSignerAddress: err = %v, want the missing public key", err)
	}
}

// The Cosmos send path works with a signer that has no key to give, and
// broadcasts nothing when that signer answers with another key's signature.
func TestCosmosSendPath_UsesASignerThatNeverReleasesItsKey(t *testing.T) {
	send := func(t *testing.T, signer CosmosSigner, mock *cosmosOOGRPC) (uint64, int, error) {
		t.Helper()
		h := &Handler{}
		h.SetSigner(signerSource{cosmos: signer})
		return h.sendCosmosTxBatchWithSplitting(
			context.Background(), newCosmosOOGEndpoint(t, mock), []sdk.Msg{cosmosOOGTestMessage()}, 7, 10, true)
	}

	t.Run("signs and broadcasts", func(t *testing.T) {
		configureCosmosOOGTest(t)
		setCosmosCaps(t, 0, 0)
		t.Setenv("COSMOS_PRIVATE_KEY", "") // nothing for the env source to read
		key, _ := testCosmosKeys(t)
		mock := &cosmosOOGRPC{t: t}

		nextSequence, succeeded, err := send(t, remoteStyleCosmosSigner{pubKey: key.PubKey(), sign: key.Sign}, mock)
		if err != nil {
			t.Fatalf("send: %v", err)
		}
		if mock.broadcasts != 1 || succeeded != 1 || nextSequence != 11 {
			t.Fatalf("broadcasts:%d succeeded:%d sequence:%d, want 1, 1, 11", mock.broadcasts, succeeded, nextSequence)
		}
	})

	t.Run("a signature from another key is not broadcast", func(t *testing.T) {
		configureCosmosOOGTest(t)
		setCosmosCaps(t, 0, 0)
		t.Setenv("COSMOS_PRIVATE_KEY", "")
		key, otherKey := testCosmosKeys(t)
		mock := &cosmosOOGRPC{t: t}

		nextSequence, succeeded, err := send(t, remoteStyleCosmosSigner{pubKey: key.PubKey(), sign: otherKey.Sign}, mock)
		if err == nil || !strings.Contains(err.Error(), "does not verify under its own public key") {
			t.Fatalf("err = %v, want the verification failure", err)
		}
		if mock.broadcasts != 0 {
			t.Fatalf("broadcast %d transaction(s) with a signature that does not verify", mock.broadcasts)
		}
		// The sequence did not move: nothing was sent.
		if nextSequence != 10 || succeeded != 0 {
			t.Fatalf("result = sequence:%d succeeded:%d, want 10:0", nextSequence, succeeded)
		}
	})
}
