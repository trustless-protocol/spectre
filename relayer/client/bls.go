package client

import (
	"errors"
	"fmt"

	bls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
)

// blsSignatureDST is the domain separation tag of the consensus specs' BLS
// signatures: BLS12-381 with public keys in G1 and signatures in G2, the
// proof-of-possession ciphersuite of the IETF BLS signature draft.
const blsSignatureDST = "BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_"

// fastAggregateVerify is FastAggregateVerify: signature is the aggregate of
// signatures of message by every key in pubkeys. Keys and signature are
// compressed points. A point that does not decode, or lies outside its prime
// order subgroup, the identity as a key, or an empty key list is refused, as
// KeyValidate and the signature subgroup check require.
func fastAggregateVerify(pubkeys [][]byte, message [32]byte, signature []byte) error {
	if len(pubkeys) == 0 {
		return errors.New("no public key")
	}
	var aggregate bls12381.G1Jac
	for i, raw := range pubkeys {
		if len(raw) != bls12381.SizeOfG1AffineCompressed {
			return fmt.Errorf("public key %d is %d bytes, not %d", i, len(raw), bls12381.SizeOfG1AffineCompressed)
		}
		var key bls12381.G1Affine
		// SetBytes checks that the point is on the curve and in the subgroup.
		if _, err := key.SetBytes(raw); err != nil {
			return fmt.Errorf("public key %d: %w", i, err)
		}
		if key.IsInfinity() {
			return fmt.Errorf("public key %d is the identity", i)
		}
		aggregate.AddMixed(&key)
	}
	var aggregateKey bls12381.G1Affine
	aggregateKey.FromJacobian(&aggregate)
	if aggregateKey.IsInfinity() {
		return errors.New("the public keys aggregate to the identity")
	}

	if len(signature) != bls12381.SizeOfG2AffineCompressed {
		return fmt.Errorf("the signature is %d bytes, not %d", len(signature), bls12381.SizeOfG2AffineCompressed)
	}
	var sig bls12381.G2Affine
	if _, err := sig.SetBytes(signature); err != nil {
		return fmt.Errorf("signature: %w", err)
	}
	hashed, err := bls12381.HashToG2(message[:], []byte(blsSignatureDST))
	if err != nil {
		return fmt.Errorf("hash the message to G2: %w", err)
	}

	// e(aggregate key, H(message)) == e(G1 generator, signature).
	_, _, generator, _ := bls12381.Generators()
	var negGenerator bls12381.G1Affine
	negGenerator.Neg(&generator)
	ok, err := bls12381.PairingCheck(
		[]bls12381.G1Affine{aggregateKey, negGenerator},
		[]bls12381.G2Affine{hashed, sig},
	)
	if err != nil {
		return fmt.Errorf("pairing check: %w", err)
	}
	if !ok {
		return errors.New("the signature does not verify")
	}
	return nil
}
