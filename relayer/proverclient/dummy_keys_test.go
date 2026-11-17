package proverclient

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"testing"
)

// paddingKeyVectors are padding public keys as spectre-prover's witness.PadWithDummies
// writes them. The prover repository pins the same list, so a change to the derivation
// on either side fails a test instead of silently turning DummyKeySlot off.
var paddingKeyVectors = []struct {
	bucket, slot int
	publicKey    string
}{
	{4, 1, "ff54ac8ddc9475faef233913f6b9877a934f67b11dca4a9c1df2928522086813"},
	{4, 3, "1c24c1a1d766e4de100a208f5adfb16e64b973bf3af3f5a807bfce57d17b4e7a"},
	{16, 15, "6a6ce028d9073d5e01359c10a3b3fe0f348d98ad5ed1c04dff3fdce8596c5174"},
	{128, 127, "24d332bba37c666c3e5c5d769d26c1914d3c5cd9d3f008c249651bb010410ed4"},
}

func TestDummyKeySlotKnownAnswers(t *testing.T) {
	for _, v := range paddingKeyVectors {
		pub, err := hex.DecodeString(v.publicKey)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		bucket, slot, ok := DummyKeySlot(pub)
		if !ok || bucket != v.bucket || slot != v.slot {
			t.Fatalf("DummyKeySlot(%s) = (%d, %d, %v), want (%d, %d, true)", v.publicKey, bucket, slot, ok, v.bucket, v.slot)
		}
	}
}

// TestDummyKeySlotCoversEveryBucketSlot: every slot of every bucket maps back to itself.
func TestDummyKeySlotCoversEveryBucketSlot(t *testing.T) {
	for _, n := range paddingBuckets {
		for i := 0; i < n; i++ {
			bucket, slot, ok := DummyKeySlot(paddingKey(n, i))
			if !ok || bucket != n || slot != i {
				t.Fatalf("DummyKeySlot(padding key of bucket %d slot %d) = (%d, %d, %v)", n, i, bucket, slot, ok)
			}
		}
	}
}

func TestDummyKeySlotIgnoresOtherKeys(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	if _, _, ok := DummyKeySlot(pub); ok {
		t.Fatal("a fresh key was taken for a padding key")
	}
	if _, _, ok := DummyKeySlot(nil); ok {
		t.Fatal("an empty key was taken for a padding key")
	}
}
