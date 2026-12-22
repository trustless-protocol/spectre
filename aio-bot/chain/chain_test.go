package chain

import (
	"encoding/hex"
	"testing"
	"time"

	spectreContract "relayer/bindings/SpectreClient"
)

// Vectors from `cast keccak` over abi.encodePacked(clientId, uint8(kind),
// uint64ToBigEndian(sequence)), the path ICS24Host.sol hashes.
func TestCommitmentKey(t *testing.T) {
	cases := []struct {
		client string
		kind   byte
		seq    uint64
		want   string
	}{
		{"client-0", PacketCommitment, 7, "d2736dc08e5d9f425ac62b28b1e43c4c83edfa4ebe41f2ca0b7be098cb2dde0e"},
		{"08-wasm-17", PacketAck, 257, "4078419906dcc8f3b943909faa3488a8a18058ea59b7afdc0e10155d6caff745"},
	}
	for _, c := range cases {
		got := CommitmentKey(c.client, c.kind, c.seq)
		if hex.EncodeToString(got[:]) != c.want {
			t.Errorf("CommitmentKey(%q, %d, %d) = %x, want %s", c.client, c.kind, c.seq, got, c.want)
		}
	}
}

func TestClampRange(t *testing.T) {
	cases := []struct {
		next, head, max   uint64
		from, to, newNext uint64
		ok                bool
	}{
		{next: 101, head: 100, max: 10, newNext: 101},                               // nothing new
		{next: 100, head: 100, max: 10, from: 100, to: 100, newNext: 101, ok: true}, // one block
		{next: 10, head: 100, max: 10, from: 10, to: 19, newNext: 20, ok: true},     // capped
		{next: 10, head: 100, max: 0, from: 10, to: 100, newNext: 101, ok: true},    // no cap
	}
	for _, c := range cases {
		from, to, newNext, ok, err := clampRange(c.next, c.head, c.max)
		if err != nil || from != c.from || to != c.to || newNext != c.newNext || ok != c.ok {
			t.Errorf("clampRange(%d, %d, %d) = %d, %d, %d, %v, %v; want %d, %d, %d, %v",
				c.next, c.head, c.max, from, to, newNext, ok, err, c.from, c.to, c.newNext, c.ok)
		}
	}
}

func TestFinalityLag(t *testing.T) {
	// Finalized epoch 10 starts at slot 320; head 352 is 32 slots of 12 s past it.
	if got := FinalityLag(352, 10, 32, 12); got != 384*time.Second {
		t.Errorf("FinalityLag = %s, want 6m24s", got)
	}
	if got := FinalityLag(300, 10, 32, 12); got != 0 {
		t.Errorf("FinalityLag with head before finalized = %s, want 0", got)
	}
}

func TestMemoOncePerRound(t *testing.T) {
	var m memo[int]
	calls := 0
	compute := func() (int, error) { calls++; return calls, nil }
	for range 3 {
		if v, _ := m.get(1, compute); v != 1 {
			t.Fatalf("round 1 value = %d, want 1", v)
		}
	}
	if v, _ := m.get(2, compute); v != 2 || calls != 2 {
		t.Fatalf("round 2 value = %d after %d calls, want 2 after 2", v, calls)
	}
}

// A Cosmos packet whose send tx was not indexed yet is looked up again, within
// sendLookupWindow, keeping its first-seen time until the send is found.
func TestSendLookup(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	unfound := packetInfo{SentAt: now.Add(-5 * time.Minute), DestClient: "client-0"}
	found := packetInfo{SentAt: now.Add(-6 * time.Minute), SentAtKnown: true, Timeout: 1, DestClient: "client-0"}

	cases := []struct {
		name  string
		info  packetInfo
		known bool
		want  bool
	}{
		{"new packet", packetInfo{}, false, true},
		{"send not found yet", unfound, true, true},
		{"send found", found, true, false},
		{"not found past the window", packetInfo{SentAt: now.Add(-sendLookupWindow)}, true, false},
	}
	for _, c := range cases {
		if got := needsSendLookup(c.info, c.known, now); got != c.want {
			t.Errorf("%s: needsSendLookup = %v, want %v", c.name, got, c.want)
		}
	}

	retry := packetInfo{SentAt: now, DestClient: "client-0"} // not found again
	if got := mergeSend(unfound, true, retry); got != unfound {
		t.Errorf("not found again: %+v, want the first-seen info %+v", got, unfound)
	}
	if got := mergeSend(unfound, true, found); got != found {
		t.Errorf("found on retry: %+v, want %+v", got, found)
	}
	if got := mergeSend(packetInfo{}, false, retry); got != retry {
		t.Errorf("new packet: %+v, want %+v", got, retry)
	}
}

// duplicate_update watches the event updateConsensusState emits; the topic
// must match the SpectreClient ABI the relayer is built from.
func TestConsensusStateUpdatedTopic(t *testing.T) {
	parsed, err := spectreContract.ContractSpectreClientMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	ev, ok := parsed.Events["ConsensusStateUpdated"]
	if !ok {
		t.Fatal("SpectreClient ABI has no ConsensusStateUpdated")
	}
	if ev.ID != TopicConsensusStateUpdated {
		t.Fatalf("topic %s, ABI %s", TopicConsensusStateUpdated, ev.ID)
	}
}
