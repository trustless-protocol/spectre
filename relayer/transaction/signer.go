package transaction

import (
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"relayer/keys"
)

// EthSigner signs Ethereum transactions for one account.
//
// It signs and never hands out its key, which is what lets a KMS or an HSM stand
// behind it: those sign on request and do not release the key (#599 RLY-07).
type EthSigner interface {
	// Address is the account every transaction is signed for. It names the nonce
	// domain, so it must not change over the life of the process.
	Address() common.Address
	// SignTx returns tx signed for chainID by Address.
	SignTx(chainID *big.Int, tx *types.Transaction) (*types.Transaction, error)
}

// CosmosSigner signs for one Cosmos account, under the same rule.
type CosmosSigner interface {
	// PubKey is the account's public key: the signer address and the signer info
	// of every transaction derive from it. It must not change over the life of
	// the process.
	PubKey() cryptotypes.PubKey
	// Sign returns the signature over the sign bytes of one transaction, in the
	// form PubKey verifies. It is given the sign bytes themselves, not a digest:
	// for a secp256k1 key that is the 64-byte R || S over their SHA-256, as
	// secp256k1.PrivKey.Sign returns it.
	Sign(signBytes []byte) ([]byte, error)
}

// Signer supplies the relayer's ordinary Ethereum and Cosmos signers.
// Implementations are installed before the first send, which keeps key-source
// selection auditable and gives an external signer one integration point.
type Signer interface {
	Eth() (EthSigner, error)
	Cosmos() (CosmosSigner, error)
}

type ethKeySigner struct {
	key     *ecdsa.PrivateKey
	address common.Address
}

// NewEthKeySigner is an EthSigner over a key held in this process.
func NewEthKeySigner(key *ecdsa.PrivateKey) (EthSigner, error) {
	if key == nil {
		return nil, fmt.Errorf("no ETH private key")
	}
	publicKey, err := keys.PublicKey(key)
	if err != nil {
		return nil, fmt.Errorf("failed to derive ETH public key: %w", err)
	}
	return &ethKeySigner{key: key, address: crypto.PubkeyToAddress(*publicKey)}, nil
}

func (s *ethKeySigner) Address() common.Address { return s.address }

func (s *ethKeySigner) SignTx(chainID *big.Int, tx *types.Transaction) (*types.Transaction, error) {
	return types.SignTx(tx, types.LatestSignerForChainID(chainID), s.key)
}

type cosmosKeySigner struct {
	key secp256k1.PrivKey
}

// NewCosmosKeySigner is a CosmosSigner over a secp256k1 key held in this process.
// It keeps its own copy of keyBytes.
func NewCosmosKeySigner(keyBytes []byte) CosmosSigner {
	return &cosmosKeySigner{key: secp256k1.PrivKey{Key: append([]byte(nil), keyBytes...)}}
}

func (s *cosmosKeySigner) PubKey() cryptotypes.PubKey { return s.key.PubKey() }

func (s *cosmosKeySigner) Sign(signBytes []byte) ([]byte, error) { return s.key.Sign(signBytes) }

type envSigner struct {
	ethOnce   sync.Once
	ethSigner EthSigner
	ethErr    error

	cosmosOnce   sync.Once
	cosmosSigner CosmosSigner
	cosmosErr    error
}

// NewEnvSigner returns the default signer backed by ETH_PRIVATE_KEY and
// COSMOS_PRIVATE_KEY. Each key is parsed at most once.
func NewEnvSigner() Signer { return &envSigner{} }

func (s *envSigner) Eth() (EthSigner, error) {
	s.ethOnce.Do(func() {
		raw := os.Getenv("ETH_PRIVATE_KEY")
		if raw == "" {
			s.ethErr = fmt.Errorf("ETH_PRIVATE_KEY environment variable is required (a .env file is read only with --env-file)")
			return
		}
		key, err := keys.RestoreKey(raw)
		if err != nil {
			s.ethErr = fmt.Errorf("failed to restore ETH private key: %w", err)
			return
		}
		s.ethSigner, s.ethErr = NewEthKeySigner(key)
	})
	return s.ethSigner, s.ethErr
}

func (s *envSigner) Cosmos() (CosmosSigner, error) {
	s.cosmosOnce.Do(func() {
		raw := strings.TrimPrefix(os.Getenv("COSMOS_PRIVATE_KEY"), "0x")
		if raw == "" {
			s.cosmosErr = fmt.Errorf("COSMOS_PRIVATE_KEY environment variable is required (a .env file is read only with --env-file)")
			return
		}
		keyBytes, err := hex.DecodeString(raw)
		if err != nil {
			s.cosmosErr = fmt.Errorf("failed to decode COSMOS_PRIVATE_KEY: %w", err)
			return
		}
		s.cosmosSigner = NewCosmosKeySigner(keyBytes)
	})
	return s.cosmosSigner, s.cosmosErr
}

// ethSigner and cosmosSigner are what every send path asks the installed Signer
// through. A source that returns no signer and no error is refused here, instead
// of the process stopping on a nil pointer at the first send.
func (h *Handler) ethSigner() (EthSigner, error) {
	signer, err := h.keySigner().Eth()
	if err != nil {
		return nil, err
	}
	if signer == nil {
		return nil, errors.New("the signer source returned no ETH signer")
	}
	return signer, nil
}

func (h *Handler) cosmosSigner() (CosmosSigner, error) {
	signer, err := h.keySigner().Cosmos()
	if err != nil {
		return nil, err
	}
	if signer == nil {
		return nil, errors.New("the signer source returned no Cosmos signer")
	}
	if signer.PubKey() == nil {
		return nil, errors.New("the Cosmos signer has no public key")
	}
	return signer, nil
}

// signCosmos has signer sign the sign bytes of one transaction and checks the
// signature under the signer's own public key before the transaction is built
// around it: the Cosmos mirror of signEthTx. A key held in this process cannot
// fail the check. A remote signer that answers for another key would otherwise be
// found out by the chain, as a signature failure with no hint of which key signed.
func signCosmos(signer CosmosSigner, signBytes []byte) ([]byte, error) {
	signature, err := signer.Sign(signBytes)
	if err != nil {
		return nil, err
	}
	if !signer.PubKey().VerifySignature(signBytes, signature) {
		return nil, errors.New("the Cosmos signer returned a signature that does not verify under its own public key")
	}
	return signature, nil
}

// signEthTx has signer sign tx for chainID and checks the result before anything
// is sent: the signature must recover to the signer's own address on that chain.
//
// A key held in this process cannot fail the check. A signer in front of a remote
// key can be pointed at the wrong key or the wrong chain, and a transaction from
// another account would spend that account's nonce while this process went on
// counting its own.
func signEthTx(signer EthSigner, chainID *big.Int, tx *types.Transaction) (*types.Transaction, error) {
	signed, err := signer.SignTx(chainID, tx)
	if err != nil {
		return nil, err
	}
	if signed == nil {
		return nil, fmt.Errorf("the ETH signer returned no transaction")
	}
	chainSigner := types.LatestSignerForChainID(chainID)
	from, err := types.Sender(chainSigner, signed)
	if err != nil {
		return nil, fmt.Errorf("the ETH signer returned a transaction that is not validly signed for chain id %s: %w", chainID, err)
	}
	if from != signer.Address() {
		return nil, fmt.Errorf("the ETH signer returned a transaction signed by %s, not by its own address %s",
			from.Hex(), signer.Address().Hex())
	}
	// The signing hash covers everything but the signature: nonce, fees, gas,
	// destination, value and data.
	if chainSigner.Hash(signed) != chainSigner.Hash(tx) {
		return nil, fmt.Errorf("the ETH signer returned a different transaction from the one it was given")
	}
	return signed, nil
}
