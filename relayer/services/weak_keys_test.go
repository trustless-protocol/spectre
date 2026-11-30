package services

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"

	relayerclient "relayer/client"
	"relayer/proverclient"

	cmted25519 "github.com/cometbft/cometbft/crypto/ed25519"

	"filippo.io/edwards25519"
)

// weakKeyVectorsPath is shared with ValidatorSetLibTest, which checks the
// Solidity copy of isWeakEd25519Key against the same vectors.
const weakKeyVectorsPath = "../../test/fixtures/weak_ed25519_keys.json"

func loadWeakKeyVectors(t *testing.T) (weak, notWeak [][]byte) {
	t.Helper()
	raw, err := os.ReadFile(weakKeyVectorsPath)
	if err != nil {
		t.Fatalf("read %s: %v", weakKeyVectorsPath, err)
	}
	var file struct {
		Weak    []string `json:"weak"`
		NotWeak []string `json:"notWeak"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("parse %s: %v", weakKeyVectorsPath, err)
	}
	decode := func(list []string) [][]byte {
		out := make([][]byte, 0, len(list))
		for _, s := range list {
			b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
			if err != nil || len(b) != 32 {
				t.Fatalf("bad vector %q: %v", s, err)
			}
			out = append(out, b)
		}
		return out
	}
	return decode(file.Weak), decode(file.NotWeak)
}

// smallOrderEncodings derives every 32-byte encoding of every small-order point
// from the curve, rather than trusting a table: the multiples of an order-8
// point, each written with y and with y + p where that fits in 255 bits, and
// with both sign bits, keeping the encodings that decode to that point
// (filippo.io/edwards25519 accepts non-canonical encodings, as ZIP-215 does).
func smallOrderEncodings(t *testing.T) map[string][]byte {
	t.Helper()
	generator, err := new(edwards25519.Point).SetBytes(weakKeyOrder8A[:])
	if err != nil {
		t.Fatalf("decode the order-8 point: %v", err)
	}
	p := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	out := make(map[string][]byte)
	point := edwards25519.NewIdentityPoint()
	for k := 0; k < 8; k++ {
		y := littleEndianToInt(point.Bytes())
		y.SetBit(y, 255, 0)
		for _, candidate := range []*big.Int{y, new(big.Int).Add(y, p)} {
			if candidate.BitLen() > 255 {
				continue
			}
			for _, sign := range []byte{0, 0x80} {
				enc := intToLittleEndian32(candidate)
				enc[31] |= sign
				decoded, err := new(edwards25519.Point).SetBytes(enc)
				if err != nil || decoded.Equal(point) != 1 {
					continue
				}
				out[hex.EncodeToString(enc)] = enc
			}
		}
		point.Add(point, generator)
	}
	if point.Equal(edwards25519.NewIdentityPoint()) != 1 {
		t.Fatal("the generator is not of order 8")
	}
	return out
}

func littleEndianToInt(le []byte) *big.Int {
	be := make([]byte, len(le))
	for i := range le {
		be[len(le)-1-i] = le[i]
	}
	return new(big.Int).SetBytes(be)
}

func intToLittleEndian32(v *big.Int) []byte {
	be := v.FillBytes(make([]byte, 32))
	le := make([]byte, 32)
	for i := range be {
		le[31-i] = be[i]
	}
	return le
}

// TestWeakEd25519KeyVectors pins the Go copy of the rule to the shared vectors,
// and the vectors to the curve: every encoding of a small-order point must be
// listed and reported weak.
func TestWeakEd25519KeyVectors(t *testing.T) {
	weak, notWeak := loadWeakKeyVectors(t)
	listed := make(map[string]bool, len(weak))
	for _, key := range weak {
		listed[hex.EncodeToString(key)] = true
		if !isWeakEd25519Key(key) {
			t.Errorf("listed weak but not reported weak: %x", key)
		}
	}
	for _, key := range notWeak {
		if isWeakEd25519Key(key) {
			t.Errorf("listed notWeak but reported weak: %x", key)
		}
	}

	derived := smallOrderEncodings(t)
	if len(derived) != 14 {
		t.Fatalf("derived %d encodings of the small-order points, want 14", len(derived))
	}
	for name, enc := range derived {
		if !listed[name] {
			t.Errorf("small-order encoding %s missing from %s", name, weakKeyVectorsPath)
		}
		if !isWeakEd25519Key(enc) {
			t.Errorf("small-order encoding %s not reported weak", name)
		}
	}
}

func TestIsWeakEd25519Key_OrdinaryKeys(t *testing.T) {
	for i := 0; i < 10_000; i++ {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate key: %v", err)
		}
		if isWeakEd25519Key(pub) {
			t.Fatalf("a random key is reported weak: %x", pub)
		}
	}
	if isWeakEd25519Key(make([]byte, 31)) {
		t.Fatal("a 31-byte key is reported weak; only 32-byte Ed25519 keys are in scope")
	}
}

// rekeyWithWeakKey gives validator idx the small-order key pub and a vote made
// with no private key: R = [r]B and S = r, retried until crypto/ed25519 (which
// checks cofactorless) accepts it, about ord(pub) tries. It fails the test if
// the circuit could not prove the vote, since the extractor would then skip the
// signer for that reason and the test would show nothing.
func rekeyWithWeakKey(t *testing.T, lb *relayerclient.LightBlock, chainID string, idx int, pub []byte) cmted25519.PubKey {
	t.Helper()
	commit := lb.SignedHeader.Commit
	vote := commit.VoteSignBytes(chainID, int32(idx))
	var sig []byte
	for try := 0; try < 1024 && sig == nil; try++ {
		var seed [64]byte
		if _, err := rand.Read(seed[:]); err != nil {
			t.Fatalf("rand: %v", err)
		}
		r, err := edwards25519.NewScalar().SetUniformBytes(seed[:])
		if err != nil {
			t.Fatalf("scalar: %v", err)
		}
		candidate := append(new(edwards25519.Point).ScalarBaseMult(r).Bytes(), r.Bytes()...)
		if ed25519.Verify(pub, vote, candidate) {
			sig = candidate
		}
	}
	if sig == nil {
		t.Fatalf("no keyless vote under %x that crypto/ed25519 accepts", pub)
	}
	if err := proverclient.CheckCircuitEncoding(pub, sig); err != nil {
		t.Fatalf("the circuit cannot prove the keyless vote under %x: %v", pub, err)
	}
	cmtPub := cmted25519.PubKey(pub)
	if !cmtPub.VerifySignature(vote, sig) {
		t.Fatal("CometBFT rejects the keyless vote; the test would not model a real commit")
	}
	lb.ValSet.Validators[idx].PubKey = cmtPub
	lb.ValSet.Validators[idx].Address = cmtPub.Address()
	commit.Signatures[idx].ValidatorAddress = cmtPub.Address()
	commit.Signatures[idx].Signature = sig
	return cmtPub
}

// orderEightKey returns a fresh copy of an encoding of a point of order 8, so a
// test that changes a key in place cannot change the constant isWeakEd25519Key
// compares against. Its votes pass crypto/ed25519, CometBFT and
// proverclient.CheckCircuitEncoding.
func orderEightKey() []byte {
	key := weakKeyOrder8B
	return key[:]
}

// TestExtractValidatorSignatures_SkipsWeakKeySigner is the #613 10.2 regression
// on the relayer side. The highest-power validator signs with a keyless vote
// under an order-8 key. Before the fix it was selected first; SpectreClient now
// does not count it, so the quorum must come from the others, and the validator
// is reported once at WARN.
func TestExtractValidatorSignatures_SkipsWeakKeySigner(t *testing.T) {
	freshReportedKeys(t, &weakKeySigners)
	chainID := "test-chain"
	// Sorted by power, the 30 is index 0. Without it 70 of 100 still sign.
	lb := makeSignedCommit(t, chainID, []int64{30, 25, 25, 20}, []bool{true, true, true, true})
	weak := rekeyWithWeakKey(t, lb, chainID, 0, orderEightKey())

	var got *ExtractorResult
	var err error
	logs := captureLog(t, func() { got, err = ExtractValidatorSignatures(lb, chainID, 4) })
	if err != nil {
		t.Fatalf("ExtractValidatorSignatures: %v", err)
	}
	for _, s := range append(append([]proverclient.ValidatorSignature{}, got.Candidates...), got.Signatures...) {
		if s.Index == 0 {
			t.Fatal("the validator with the weak key was kept")
		}
	}
	if len(got.Signatures) != 3 {
		t.Fatalf("selected %d signers, want the other 3", len(got.Signatures))
	}
	wantWarn := fmt.Sprintf("WARN [ExtractValidatorSignatures] skipping validator %s (index 0, power 30, pubkey %X) at height 100: "+
		"its key is a small-order Ed25519 point", weak.Address(), weak.Bytes())
	if !strings.Contains(logs, wantWarn) {
		t.Fatalf("missing warning, want %q in:\n%s", wantWarn, logs)
	}

	logs = captureLog(t, func() { _, err = ExtractValidatorSignatures(lb, chainID, 4) })
	if err != nil {
		t.Fatalf("second ExtractValidatorSignatures: %v", err)
	}
	if !strings.HasPrefix(logs, "DEBUG [ExtractValidatorSignatures] skipping validator "+weak.Address().String()) {
		t.Fatalf("a repeat must log at DEBUG, got:\n%s", logs)
	}
}

// TestExtractValidatorSignatures_NoQuorumWithoutTheWeakKeySigner: when the
// others fall short, extraction fails rather than count a vote anyone can make.
func TestExtractValidatorSignatures_NoQuorumWithoutTheWeakKeySigner(t *testing.T) {
	chainID := "test-chain"
	// Without the 40 only 60 of 100 sign, below the 67 quorum.
	lb := makeSignedCommit(t, chainID, []int64{40, 30, 20, 10}, []bool{true, true, true, true})
	rekeyWithWeakKey(t, lb, chainID, 0, make([]byte, 32)) // the all-zero key: order 4

	var err error
	captureLog(t, func() { _, err = ExtractValidatorSignatures(lb, chainID, 4) })
	if err == nil || !strings.Contains(err.Error(), "insufficient voting power") {
		t.Fatalf("err = %v, want insufficient voting power", err)
	}
}

// TestPinnedSet_WeakKeyCountsZero: the pinned selection and the overlap that
// drives rotation give a weak key no power, while the total keeps it, as
// SpectreClient._verifyQuorum does.
func TestPinnedSet_WeakKeyCountsZero(t *testing.T) {
	var weak, a, b [32]byte
	copy(weak[:], orderEightKey())
	a[0], b[0] = 0x11, 0x12

	candidates := []proverclient.ValidatorSignature{
		{Index: 0, PublicKey: weak[:], Power: 30, Active: true},
		{Index: 1, PublicKey: a[:], Power: 40, Active: true},
		{Index: 2, PublicKey: b[:], Power: 30, Active: true},
	}
	pinned := pinnedCosmosValidatorSet{
		indices:      []uint32{0, 1, 2},
		pubkeys:      [][32]byte{weak, a, b},
		votingPowers: []uint64{30, 40, 30},
		totalPower:   100,
	}

	if got := pinned.powerByPubkey()[weak]; got != 0 {
		t.Fatalf("weak key counts %d, want 0", got)
	}
	if got := pinnedOverlapPower(candidates, pinned); got != 70 {
		t.Fatalf("overlap = %d, want 70 (the weak key adds nothing)", got)
	}
	// Counting the weak key, 40 + 30 of it would be selected; the contract wants 40 + 30 of b.
	selected, err := selectSignaturesForPinnedSet(candidates, pinned, 4)
	if err != nil {
		t.Fatalf("select signatures: %v", err)
	}
	if len(selected) != 2 || selected[0].Index != 1 || selected[1].Index != 2 {
		t.Fatalf("selected %+v, want indices 1 and 2", selected)
	}

	// Without b the ordinary keys hold 40 of 100: no proof can reach quorum on chain.
	if _, err := selectSignaturesForPinnedSet(candidates[:2], pinned, 4); err == nil ||
		!strings.Contains(err.Error(), "insufficient pinned-set quorum") {
		t.Fatalf("err = %v, want insufficient pinned-set quorum", err)
	}
}
