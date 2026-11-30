package client

import (
	"strings"
	"testing"
)

// TestVerifyNextSyncCommittee_AcceptsARecordedDevnetUpdate verifies a sync
// aggregate that a real sync committee signed: the recorded devnet update,
// attested at slot 80 and signed at slot 81 by all 32 members of the committee
// of period 1. A wrong signing domain, signing root or pairing equation fails it.
func TestVerifyNextSyncCommittee_AcceptsARecordedDevnetUpdate(t *testing.T) {
	recorded, header := recordedDevnetUpdate(t)
	// The checkpoint is the update's finalized header, at slot 64, in period 1;
	// the committee that signed is period 1's, the one the header calls Next.
	cs := *recorded
	cs.LatestSlot = 64
	signers := header.ActiveSyncCommittee.Next
	if signers == nil {
		t.Fatal("the recorded header carries no signing committee")
	}

	t.Run("the recorded update verifies", func(t *testing.T) {
		update := header.ConsensusUpdate
		signed, err := VerifyNextSyncCommittee(&cs, &update, signers)
		if err != nil || signed != 32 {
			t.Fatalf("signed = %d, err = %v; want all 32 members", signed, err)
		}
	})

	t.Run("under another genesis validators root it does not", func(t *testing.T) {
		other := cs
		other.GenesisValidatorsRoot = "0x" + strings.Repeat("4b", 32)
		update := header.ConsensusUpdate
		_, err := VerifyNextSyncCommittee(&other, &update, signers)
		if err == nil || !strings.Contains(err.Error(), "the signature does not verify") {
			t.Fatalf("err = %v; want the signature refused", err)
		}
	})

	t.Run("with a member left out of the bits it does not", func(t *testing.T) {
		update := header.ConsensusUpdate
		update.SyncAggregate.SyncCommitteeBits = "0xfffffffe"
		_, err := VerifyNextSyncCommittee(&cs, &update, signers)
		if err == nil || !strings.Contains(err.Error(), "the signature does not verify") {
			t.Fatalf("err = %v; want the signature refused", err)
		}
	})

	t.Run("checked against a committee that did not sign it it does not", func(t *testing.T) {
		update := header.ConsensusUpdate
		// The update's own next committee: real keys of the same size that did not
		// sign this header.
		_, err := VerifyNextSyncCommittee(&cs, &update, update.NextSyncCommittee)
		if err == nil || !strings.Contains(err.Error(), "the signature does not verify") {
			t.Fatalf("err = %v; want the signature refused", err)
		}
	})
}

func TestFastAggregateVerify_RefusesMalformedInput(t *testing.T) {
	_, header := recordedDevnetUpdate(t)
	keys, err := header.ActiveSyncCommittee.Next.blsPubkeys()
	if err != nil {
		t.Fatal(err)
	}
	signature, err := parseFixedHex("signature", header.ConsensusUpdate.SyncAggregate.SyncCommitteeSignature, 96)
	if err != nil {
		t.Fatal(err)
	}
	notOnCurve := append([]byte{0x80}, make([]byte, 47)...)
	notOnCurve[47] = 5
	identity := append([]byte{0xc0}, make([]byte, 47)...)
	for name, tc := range map[string]struct {
		keys      [][]byte
		signature []byte
		want      string
	}{
		"no key":                {nil, signature, "no public key"},
		"a short key":           {[][]byte{keys[0][:47]}, signature, "public key 0 is 47 bytes"},
		"a key off the curve":   {[][]byte{notOnCurve}, signature, "public key 0:"},
		"the identity as a key": {[][]byte{identity}, signature, "public key 0 is the identity"},
		"a short signature":     {keys, signature[:95], "the signature is 95 bytes"},
		"a signature of another message": {
			keys, signature, "the signature does not verify",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := fastAggregateVerify(tc.keys, [32]byte{1}, tc.signature)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v; want %q", err, tc.want)
			}
		})
	}
}
