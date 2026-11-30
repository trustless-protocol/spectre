package services

import "bytes"

// isWeakEd25519Key mirrors ValidatorSetLib.isWeakEd25519Key: it reports a
// validator key whose vote SpectreClient never counts toward quorum (#613 10.2).
// Such a key is either a small-order point, under which anyone can produce a
// vote that the circuit and CometBFT accept (R = [r]B, S = r), or a
// non-canonical encoding (y >= p), which the circuit cannot prove.
//
// SpectreClient keeps the power of such a validator in the pinned total, so the
// relayer must count the validator as zero when it selects signers; otherwise
// it builds proofs that miss quorum on chain. test/fixtures/weak_ed25519_keys.json
// holds the vectors both copies are tested against.
func isWeakEd25519Key(pub []byte) bool {
	if len(pub) != 32 {
		return false
	}
	var enc [32]byte
	copy(enc[:], pub)
	enc[31] &= 0x7f // clear the sign bit, so both signs of a point match
	// The encoding is y in little-endian: enc[0] is the least significant byte of y.
	switch {
	case bytes.Equal(enc[1:], weakKeyYHighZero):
		return enc[0] <= 1 // y = 0 (order 4) or y = 1 (the identity)
	case bytes.Equal(enc[1:], weakKeyYHighTop):
		return enc[0] >= 0xec // y = p - 1 (order 2) or y >= p = 2^255 - 19
	}
	return enc == weakKeyOrder8A || enc == weakKeyOrder8B
}

var (
	// weakKeyYHighZero is bytes 1..31 of y = 0 and of y = 1.
	weakKeyYHighZero = make([]byte, 31)
	// weakKeyYHighTop is bytes 1..31 of every y in [p - 1, 2^255).
	weakKeyYHighTop = append(bytes.Repeat([]byte{0xff}, 30), 0x7f)

	// weakKeyOrder8A and weakKeyOrder8B are the two y of the points of order 8.
	weakKeyOrder8A = [32]byte{
		0x26, 0xe8, 0x95, 0x8f, 0xc2, 0xb2, 0x27, 0xb0, 0x45, 0xc3, 0xf4, 0x89, 0xf2, 0xef, 0x98, 0xf0,
		0xd5, 0xdf, 0xac, 0x05, 0xd3, 0xc6, 0x33, 0x39, 0xb1, 0x38, 0x02, 0x88, 0x6d, 0x53, 0xfc, 0x05,
	}
	weakKeyOrder8B = [32]byte{
		0xc7, 0x17, 0x6a, 0x70, 0x3d, 0x4d, 0xd8, 0x4f, 0xba, 0x3c, 0x0b, 0x76, 0x0d, 0x10, 0x67, 0x0f,
		0x2a, 0x20, 0x53, 0xfa, 0x2c, 0x39, 0xcc, 0xc6, 0x4e, 0xc7, 0xfd, 0x77, 0x92, 0xac, 0x03, 0x7a,
	}
)
