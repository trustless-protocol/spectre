package relay

import (
	"context"
	"errors"
	"fmt"
	"relayer/chain"
	"relayer/services"
	"slices"
	"strings"
	"testing"
	"time"

	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
)

// ackNotes records what a module told the owed-acknowledgement ledger, in
// order.
type ackNotes struct {
	packets []string
	stages  []services.AckStage
}

func (n *ackNotes) note(raw []byte, stage services.AckStage) {
	n.packets = append(n.packets, string(raw))
	n.stages = append(n.stages, stage)
}

// #643: the module is the only thing that knows what happened to an
// acknowledgement it was handed. Each exit of a pass has to say so, or the
// overdue report falls back to "not observed" for one that was.
func TestAckObserver_NotesHowFarAnAcknowledgementGot(t *testing.T) {
	ack := chain.Event{Type: chain.AckPacket, Sequence: 7, Height: 21, Raw: []byte("pkt-7")}
	seen, waiting, failing, held := services.AckSeen, services.AckAwaitingHeight, services.AckRelayFailing, services.AckHeld

	// settled is what the module handed the settlement hook.
	var settled []string
	run := func(t *testing.T, src *mockSource, dst chain.Destination, builder chain.Builder, opts ...Option) (*Module, *ackNotes) {
		t.Helper()
		settled = nil
		notes := &ackNotes{}
		watch := WithAckWatch(0, 0, nil, func(raw []byte) { settled = append(settled, string(raw)) }, notes.note, nil)
		m := NewModule("eth->cosmos", "client-0", src, dst, builder, append(opts, watch)...)
		return m, notes
	}

	// The case the old report called "never seen": observed, and parked until
	// the source height it was written at can be proven.
	t.Run("above the relayable height it is waiting", func(t *testing.T) {
		m, notes := run(t, &mockSource{latest: 100, relayable: 10}, &mockDest{}, &mockBuilder{})

		if requeue := m.handleBatch(context.Background(), []chain.Event{ack}); len(requeue) != 1 {
			t.Fatalf("requeue = %v, want the acknowledgement kept", requeue)
		}
		if !slices.Equal(notes.stages, []services.AckStage{seen, waiting}) {
			t.Fatalf("notes = %v, want seen then waiting", notes.stages)
		}
	})

	// Provable on the source, but the destination client stopped short of it:
	// the operator looks at client updates, not at finality.
	t.Run("above what the destination client covers it is waiting for the client", func(t *testing.T) {
		m, notes := run(t, &mockSource{latest: 100}, &mockDest{}, &mockBuilder{forceHeight: 15})

		m.handleBatch(context.Background(), []chain.Event{ack})

		if !slices.Equal(notes.stages, []services.AckStage{seen, services.AckAwaitingClient}) {
			t.Fatalf("notes = %v, want seen then waiting for the client", notes.stages)
		}
	})

	t.Run("a proof that fails is failing", func(t *testing.T) {
		for name, src := range map[string]*mockSource{
			"transient": {latest: 100, failMembershipOn: map[string]bool{"pkt-7": true}},
			"permanent": {latest: 100, permanentMembershipOn: map[string]bool{"pkt-7": true}},
		} {
			m, notes := run(t, src, &mockDest{}, &mockBuilder{})

			m.handleBatch(context.Background(), []chain.Event{ack})

			if !slices.Equal(notes.stages, []services.AckStage{seen, failing}) {
				t.Fatalf("%s: notes = %v, want seen then failing", name, notes.stages)
			}
		}
	})

	t.Run("a submission that fails is failing", func(t *testing.T) {
		for name, relayErr := range map[string]error{
			"transient": errors.New("rpc blip"),
			"permanent": chain.Permanent(errors.New("reverted")),
		} {
			m, notes := run(t, &mockSource{latest: 100}, &mockDest{relayErr: relayErr}, &mockBuilder{})

			m.handleBatch(context.Background(), []chain.Event{ack})

			if len(notes.stages) < 2 || notes.stages[len(notes.stages)-1] != failing {
				t.Fatalf("%s: notes = %v, want the last one failing", name, notes.stages)
			}
		}
	})

	// Nothing after "seen": the settlement is what closes the record, and a note
	// written after it would describe an acknowledgement that is home.
	t.Run("a relayed acknowledgement is noted as seen and then settled", func(t *testing.T) {
		m, notes := run(t, &mockSource{latest: 100}, &mockDest{}, &mockBuilder{})

		m.handleBatch(context.Background(), []chain.Event{ack})

		if !slices.Equal(notes.stages, []services.AckStage{seen}) {
			t.Fatalf("notes = %v, want seen alone", notes.stages)
		}
		if !slices.Equal(settled, []string{"pkt-7"}) {
			t.Fatalf("settled = %v, want the relayed acknowledgement", settled)
		}
	})

	// The source frontier is part of relaying it: a pass that cannot read it
	// failed to relay the acknowledgement.
	t.Run("while the source frontier is failing it is failing", func(t *testing.T) {
		m, notes := run(t, &mockSource{latest: 100, relayableErr: errors.New("rpc down")}, &mockDest{}, &mockBuilder{})

		m.handleBatch(context.Background(), []chain.Event{ack})

		if !slices.Equal(notes.stages, []services.AckStage{seen, failing}) {
			t.Fatalf("notes = %v, want seen then failing", notes.stages)
		}
	})

	t.Run("a client update that fails is failing", func(t *testing.T) {
		m, notes := run(t, &mockSource{latest: 100}, &mockDest{updateErr: errors.New("prover unavailable")}, &mockBuilder{})

		m.handleBatch(context.Background(), []chain.Event{ack})

		if !slices.Equal(notes.stages, []services.AckStage{seen, failing}) {
			t.Fatalf("notes = %v, want seen then failing", notes.stages)
		}
	})

	// A hold on the path outranks the stage the pass reached: it is what every
	// later pass meets first.
	t.Run("on a held path it is held", func(t *testing.T) {
		dst := &statusDest{mockDest: mockDest{updateErr: errFrozenRevert}, status: "Frozen"}
		m, notes := run(t, &mockSource{latest: 100}, dst, &mockBuilder{})

		m.handleBatch(context.Background(), []chain.Event{ack}) // arms the hold
		if !slices.Equal(notes.stages, []services.AckStage{seen, held}) {
			t.Fatalf("pass that armed the hold: notes = %v, want seen then held", notes.stages)
		}

		notes.stages = nil
		m.handleBatch(context.Background(), []chain.Event{ack}) // stopped at the hold
		if !slices.Equal(notes.stages, []services.AckStage{seen, held}) {
			t.Fatalf("pass stopped by the hold: notes = %v, want seen then held", notes.stages)
		}
	})

	// A partial commit: the delivered head is settled and gets no note after it,
	// the tail failed.
	t.Run("a partial commit settles the head and fails the tail", func(t *testing.T) {
		second := chain.Event{Type: chain.AckPacket, Sequence: 8, Height: 21, Raw: []byte("pkt-8")}
		dst := &mockDest{relayErr: errors.New("rpc blip"), relayCommit: 1}
		m, notes := run(t, &mockSource{latest: 100}, dst, &mockBuilder{})

		m.handleBatch(context.Background(), []chain.Event{ack, second})

		if !slices.Equal(settled, []string{"pkt-7"}) {
			t.Fatalf("settled = %v, want the committed head", settled)
		}
		var head, tail []services.AckStage
		for i, packet := range notes.packets {
			switch packet {
			case "pkt-7":
				head = append(head, notes.stages[i])
			case "pkt-8":
				tail = append(tail, notes.stages[i])
			}
		}
		if !slices.Equal(head, []services.AckStage{seen}) {
			t.Fatalf("head notes = %v, want seen alone: nothing may follow its settlement", head)
		}
		if !slices.Equal(tail, []services.AckStage{seen, failing}) {
			t.Fatalf("tail notes = %v, want seen then failing", tail)
		}
	})

	// A dropped acknowledgement is filtered out of a flush pass before the batch
	// sees it, so the drop ledger's own check has to say it.
	t.Run("held after a permanent failure it is failing, on a flush pass too", func(t *testing.T) {
		ledger, err := services.NewDropLedger("")
		if err != nil {
			t.Fatal(err)
		}
		m, notes := run(t, &mockSource{latest: 100}, &mockDest{}, &mockBuilder{}, WithDropLedger(ledger))
		if _, err := ledger.Record(chain.AckPacket, ack.Sequence, ack.Raw, "reverted", time.Now()); err != nil {
			t.Fatal(err)
		}

		if kept, held := m.dropHeld([]chain.Event{ack}); len(kept) != 0 || held != 1 {
			t.Fatalf("dropHeld kept %d and held %d; the fixture is wrong", len(kept), held)
		}
		if !slices.Equal(notes.stages, []services.AckStage{failing}) {
			t.Fatalf("flush pass notes = %v, want failing", notes.stages)
		}

		notes.stages = nil
		m.handleBatch(context.Background(), []chain.Event{ack})
		if !slices.Equal(notes.stages, []services.AckStage{seen, failing}) {
			t.Fatalf("batch notes = %v, want seen then failing", notes.stages)
		}
	})

	// The ledger holds acknowledgements. A send has its own record (the pending
	// tracker) and a timeout owes nothing.
	t.Run("only acknowledgements are noted", func(t *testing.T) {
		m, notes := run(t, &mockSource{latest: 100, relayable: 10}, &mockDest{}, &mockBuilder{})

		m.handleBatch(context.Background(), []chain.Event{
			{Type: chain.SendPacket, Sequence: 8, Height: 21, Raw: []byte("pkt-8")},
			{Type: chain.TimeoutPacket, Sequence: 9, Height: 21, Raw: []byte("pkt-9")},
		})

		if len(notes.stages) != 0 {
			t.Fatalf("noted %v for %v; only an acknowledgement is owed", notes.stages, notes.packets)
		}
	})

	// The destination already holds it. Its debt stays open until the
	// settlement event closes it, so the report must say settled, not "not
	// observed" -- on the live path and on a flush pass alike.
	t.Run("a settled acknowledgement is noted as settled", func(t *testing.T) {
		m, notes := run(t, &mockSource{latest: 100}, &settledDest{}, &mockBuilder{})

		m.handleBatch(context.Background(), []chain.Event{ack})
		if !slices.Equal(notes.stages, []services.AckStage{services.AckSettledNotCleared}) {
			t.Fatalf("live notes = %v, want settled alone", notes.stages)
		}

		notes.stages = nil
		if kept := m.dropSettled(context.Background(), []chain.Event{ack}); len(kept) != 0 {
			t.Fatalf("dropSettled kept %d; the fixture is wrong", len(kept))
		}
		if !slices.Equal(notes.stages, []services.AckStage{services.AckSettledNotCleared}) {
			t.Fatalf("flush notes = %v, want settled", notes.stages)
		}
	})

	t.Run("an acknowledgement the packet filter refuses is held", func(t *testing.T) {
		m, notes := run(t, &mockSource{latest: 100}, &mockDest{}, &mockBuilder{},
			WithPacketFilter(func(chain.EventType, []byte) error { return errors.New("port not allowed") }))

		m.handleBatch(context.Background(), []chain.Event{ack})

		if !slices.Equal(notes.stages, []services.AckStage{held}) {
			t.Fatalf("notes = %v, want held alone", notes.stages)
		}
	})
}

// The blocker of the first review of #643: a stage is what the LAST pass
// found, so "waiting for a relayable source height" ends with the wait, and
// the report then names what the acknowledgement is stuck on now. Through the
// real ledger, as the report reads it.
func TestAckObserver_TheStageFollowsTheLatestPass(t *testing.T) {
	svc := services.New(nil, nil, services.DefaultConfig())
	packet := channeltypesv2.Packet{Sequence: 7, SourceClient: "08-wasm-0", DestinationClient: "client-0"}
	raw, err := packet.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !svc.RecordAckDue(packet) {
		t.Fatal("recording the debt failed")
	}
	observe := func(raw []byte, stage services.AckStage) {
		var pkt channeltypesv2.Packet
		if err := pkt.Unmarshal(raw); err != nil {
			t.Fatalf("decode packet: %v", err)
		}
		svc.NoteAckObserved(pkt, stage)
	}
	src := &mockSource{latest: 100, relayable: 10} // the block the ack is in is not final yet
	dst := &statusDest{active: true, status: "Active"}
	m := NewModule("eth->cosmos", "08-wasm-0", src, dst, &mockBuilder{}, WithAckWatch(0, 0, nil, nil, observe, nil))
	ack := chain.Event{Type: chain.AckPacket, Sequence: 7, Height: 21, Raw: raw, AckBytes: [][]byte{[]byte("ack")}}
	stage := func() services.AckStage {
		t.Helper()
		overdue := svc.OverdueAcks(0)
		if len(overdue) != 1 {
			t.Fatalf("overdue = %v, want the one debt", overdue)
		}
		return overdue[0].Stage
	}

	m.handleBatch(context.Background(), []chain.Event{ack})
	if got := stage(); got != services.AckAwaitingHeight {
		t.Fatalf("stage = %d, want waiting for its height", got)
	}

	// Final now, but the client update fails: what holds it up is the relay.
	src.relayable = 100
	dst.updateErr = errors.New("prover unavailable")
	m.handleBatch(context.Background(), []chain.Event{ack})
	if got := stage(); got != services.AckRelayFailing {
		t.Fatalf("stage = %d after the height was reached and the update failed, want failing", got)
	}

	// Then the client freezes: every later pass stops at the hold.
	dst.updateErr, dst.active, dst.status = errFrozenRevert, false, "Frozen"
	m.handleBatch(context.Background(), []chain.Event{ack})
	m.handleBatch(context.Background(), []chain.Event{ack})
	if got := stage(); got != services.AckHeld {
		t.Fatalf("stage = %d on a frozen client, want held", got)
	}
}

// settledDest answers every settlement question with "already settled".
type settledDest struct{ mockDest }

func (d *settledDest) PacketSettled(context.Context, chain.Event) (bool, error) { return true, nil }

func TestReportOverdueAcks(t *testing.T) {
	m := NewModule("cosmos->eth", "client-0", &mockSource{}, &mockDest{}, &mockBuilder{},
		WithAckWatch(0, 0, nil, nil, nil, func(time.Duration) []services.OverdueAck { return nil }))

	t.Run("each stage gets its own line and its own words", func(t *testing.T) {
		out := captureLog(func() {
			m.reportOverdueAcks([]services.OverdueAck{
				{Name: "seq=1 src=a", Stage: services.AckAwaitingHeight},
				{Name: "seq=2 src=a", Stage: services.AckNotObserved},
				{Name: "seq=3 src=a", Stage: services.AckRelayFailing},
				{Name: "seq=4 src=a", Stage: services.AckSeen},
				{Name: "seq=5 src=a", Stage: services.AckSettledNotCleared},
				{Name: "seq=6 src=a", Stage: services.AckNotObserved},
				{Name: "seq=7 src=a", Stage: services.AckHeld},
				{Name: "seq=8 src=a", Stage: services.AckAwaitingClient},
				{Name: "seq=9 src=a", Stage: services.AckStage(99)},
			})
		})
		lines := strings.Split(strings.TrimSpace(out), "\n")
		want := []string{
			"WARN [cosmos->eth Relay] 2 acknowledgement(s) owed for more than 15m0s, not observed by this relayer since it started: seq=2 src=a, seq=6 src=a",
			"WARN [cosmos->eth Relay] 1 acknowledgement(s) owed for more than 15m0s, observed but failing to relay: seq=3 src=a",
			"WARN [cosmos->eth Relay] 1 acknowledgement(s) owed for more than 15m0s, observed and held back by this relayer (a hold on the path, or its packet filter): seq=7 src=a",
			"WARN [cosmos->eth Relay] 1 acknowledgement(s) owed for more than 15m0s, observed and waiting for a relayable source height: seq=1 src=a",
			"WARN [cosmos->eth Relay] 1 acknowledgement(s) owed for more than 15m0s, observed and waiting for the destination client to cover its height: seq=8 src=a",
			"WARN [cosmos->eth Relay] 1 acknowledgement(s) owed for more than 15m0s, observed and not relayed yet: seq=4 src=a",
			"WARN [cosmos->eth Relay] 1 acknowledgement(s) recorded as owed for more than 15m0s, already settled on chain (the record is still open): seq=5 src=a",
			// A stage the report has no words for is still reported.
			"WARN [cosmos->eth Relay] 1 acknowledgement(s) owed for more than 15m0s: seq=9 src=a",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("report =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
		}
	})

	t.Run("a long list is capped per stage", func(t *testing.T) {
		var overdue []services.OverdueAck
		for i := 0; i < waitListLimit+3; i++ {
			overdue = append(overdue, services.OverdueAck{Name: "seq=x"})
		}
		out := captureLog(func() { m.reportOverdueAcks(overdue) })
		if !strings.Contains(out, "8 acknowledgement(s) owed") || !strings.Contains(out, ", +3 more") {
			t.Fatalf("want the count of all 8 and the tail summarised:\n%s", out)
		}
	})

	t.Run("nothing overdue writes nothing", func(t *testing.T) {
		if out := captureLog(func() { m.reportOverdueAcks(nil) }); out != "" {
			t.Fatalf("report = %q, want silence", out)
		}
	})
}

// The acceptance case of #643, through the real ledger: one send whose
// acknowledgement is observed but not yet relayable, one whose acknowledgement
// never arrives, and the report after the first is settled.
//
// The two modules are the two directions of one path, sharing one Services, as
// cmd wires them: cosmos->eth delivers the receives (and runs the watch),
// eth->cosmos is handed the acknowledgements.
func TestAckWatch_ObservedMissingAndSettled(t *testing.T) {
	svc := services.New(nil, nil, services.DefaultConfig())
	decode := func(t *testing.T, raw []byte) channeltypesv2.Packet {
		t.Helper()
		var pkt channeltypesv2.Packet
		if err := pkt.Unmarshal(raw); err != nil {
			t.Fatalf("decode packet: %v", err)
		}
		return pkt
	}
	hooks := func(t *testing.T) []Option {
		return []Option{
			WithAckWatch(0, 0,
				func(raw []byte) bool { return svc.RecordAckDue(decode(t, raw)) },
				func(raw []byte) { svc.ClearAckDue(decode(t, raw)) },
				func(raw []byte, stage services.AckStage) { svc.NoteAckObserved(decode(t, raw), stage) },
				svc.OverdueAcks),
		}
	}
	marshal := func(seq uint64) []byte {
		raw, err := (&channeltypesv2.Packet{Sequence: seq, SourceClient: "08-wasm-0", DestinationClient: "client-0"}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	observed, missing := marshal(7), marshal(8)

	cosmosToEth := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, &mockDest{}, &mockBuilder{}, hooks(t)...)
	// ETH has not finalized the block the acknowledgement was written in.
	ethSource := &mockSource{latest: 100, relayable: 10}
	ethToCosmos := NewModule("eth->cosmos", "08-wasm-0", ethSource, &mockDest{}, &mockBuilder{}, hooks(t)...)

	// Both receives are delivered: both acknowledgements are now owed.
	cosmosToEth.handleBatch(context.Background(), []chain.Event{
		{Type: chain.SendPacket, Sequence: 7, Height: 5, Raw: observed},
		{Type: chain.SendPacket, Sequence: 8, Height: 5, Raw: missing},
	})
	// Only the first acknowledgement ever reaches the return leg.
	ackEvent := chain.Event{Type: chain.AckPacket, Sequence: 7, Height: 21, Raw: observed, AckBytes: [][]byte{[]byte("ack")}}
	ethToCosmos.handleBatch(context.Background(), []chain.Event{ackEvent})

	report := func() string {
		return captureLog(func() { cosmosToEth.reportOverdueAcks(svc.OverdueAcks(0)) })
	}

	before := report()
	if !strings.Contains(before, "observed and waiting for a relayable source height: seq=7 src=08-wasm-0") {
		t.Errorf("the observed acknowledgement must be reported as waiting, still owed:\n%s", before)
	}
	if !strings.Contains(before, "not observed by this relayer since it started: seq=8 src=08-wasm-0") {
		t.Errorf("the missing acknowledgement must be reported as not observed:\n%s", before)
	}
	if strings.Contains(before, "never seen") {
		t.Errorf("no acknowledgement may be called never seen:\n%s", before)
	}

	// ETH finalizes, the return leg relays the acknowledgement, the debt closes.
	ethSource.relayable = 100
	ethToCosmos.handleBatch(context.Background(), []chain.Event{ackEvent})

	after := report()
	if strings.Contains(after, "seq=7") {
		t.Errorf("the settled acknowledgement is still reported:\n%s", after)
	}
	if !strings.Contains(after, "not observed by this relayer since it started: seq=8 src=08-wasm-0") {
		t.Errorf("the missing acknowledgement must stay reported:\n%s", after)
	}
}

// A flush pass that stalls on its first batch leaves the rest for the next
// pass. Those acknowledgements were listed all the same, and unnoted they read
// as not observed -- after a restart with a backlog behind a hold, that was
// every acknowledgement but the first batch's (#643 review).
func TestAckObserver_AFlushPassThatStallsNotesWhatItDidNotReach(t *testing.T) {
	acks := func(n int) []chain.Event {
		events := make([]chain.Event, n)
		for i := range events {
			seq := uint64(i + 1)
			events[i] = chain.Event{Type: chain.AckPacket, Sequence: seq, Height: 10,
				Raw: fmt.Appendf(nil, "ack-%d", seq), AckBytes: [][]byte{[]byte("ok")}}
		}
		return events
	}
	lastNotes := func(notes *ackNotes) map[string]services.AckStage {
		last := map[string]services.AckStage{}
		for i, packet := range notes.packets {
			last[packet] = notes.stages[i]
		}
		return last
	}

	t.Run("behind a hold, every acknowledgement it listed is held", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100}, candidate: acks(6)}
		notes := &ackNotes{}
		m := NewModule("eth->cosmos", "client-0", src, &batchRecordingDest{}, &mockBuilder{},
			WithPacketFlush(0, 2), WithAckWatch(0, 0, nil, nil, notes.note, nil))
		m.clientInactive = true
		m.clientProbeAt = time.Now().Add(time.Hour)

		captureLog(func() { m.flushOnce(context.Background(), src) })

		last := lastNotes(notes)
		for _, e := range acks(6) {
			if got, ok := last[string(e.Raw)]; !ok || got != services.AckHeld {
				t.Errorf("%s: last note %d (noted: %v), want held", e.Raw, got, ok)
			}
		}
	})

	// What stalled the first batch is not about its packets, and the next batch
	// meets it too. A stage left from an earlier pass -- waiting for a height
	// that has come since -- must not survive it (#643, second review).
	t.Run("behind a failed submission, the rest are failing too", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 5}, candidate: acks(6)}
		dst := &batchRecordingDest{}
		notes := &ackNotes{}
		m := NewModule("eth->cosmos", "client-0", src, dst, &mockBuilder{},
			WithPacketFlush(0, 2), WithAckWatch(0, 0, nil, nil, notes.note, nil))

		captureLog(func() { m.flushOnce(context.Background(), src) }) // every one waits for its height
		for packet, got := range lastNotes(notes) {
			if got != services.AckAwaitingHeight {
				t.Fatalf("%s: last note %d before the height came, want waiting; the fixture is wrong", packet, got)
			}
		}

		src.relayable = 100
		dst.relayErr = errors.New("rpc down")
		captureLog(func() { m.flushOnce(context.Background(), src) })

		last := lastNotes(notes)
		for _, e := range acks(6) {
			if got := last[string(e.Raw)]; got != services.AckRelayFailing {
				t.Errorf("%s: last note %d, want failing", e.Raw, got)
			}
		}
	})

	// A frontier that could not be read says nothing about any height, and a
	// frontier an earlier pass read must not stand in for it.
	t.Run("behind a failed frontier read, the rest are failing whatever their height", func(t *testing.T) {
		events := acks(4)
		events[2].Height, events[3].Height = 90, 90
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 50}, candidate: events}
		notes := &ackNotes{}
		m := NewModule("eth->cosmos", "client-0", src, &batchRecordingDest{}, &mockBuilder{},
			WithPacketFlush(0, 2), WithAckWatch(0, 0, nil, nil, notes.note, nil))
		captureLog(func() { m.flushOnce(context.Background(), src) }) // reads the frontier at 50

		src.relayableErr = errors.New("rpc down")
		captureLog(func() { m.flushOnce(context.Background(), src) })

		last := lastNotes(notes)
		for _, packet := range []string{"ack-3", "ack-4"} {
			if got := last[packet]; got != services.AckRelayFailing {
				t.Errorf("%s: last note %d, want failing: the frontier of an earlier pass stood in for one that failed", packet, got)
			}
		}
	})

	// A failed submission comes after the height check. An acknowledgement the
	// stalled pass would have parked above its frontier is still waiting for
	// its height, not failing (#643, third review).
	t.Run("behind a failed submission, one above the frontier is still waiting", func(t *testing.T) {
		events := acks(4)
		// The second batch: one exactly at the frontier, which the pass could
		// prove, and one above it.
		events[2].Height, events[3].Height = 50, 90
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 50}, candidate: events}
		dst := &batchRecordingDest{}
		dst.relayErr = errors.New("rpc down")
		notes := &ackNotes{}
		m := NewModule("eth->cosmos", "client-0", src, dst, &mockBuilder{},
			WithPacketFlush(0, 2), WithAckWatch(0, 0, nil, nil, notes.note, nil))

		captureLog(func() { m.flushOnce(context.Background(), src) })

		want := map[string]services.AckStage{
			"ack-1": services.AckRelayFailing, "ack-2": services.AckRelayFailing,
			"ack-3": services.AckRelayFailing, "ack-4": services.AckAwaitingHeight,
		}
		last := lastNotes(notes)
		for packet, stage := range want {
			if got := last[packet]; got != stage {
				t.Errorf("%s: last note %d, want %d", packet, got, stage)
			}
		}
	})

	// A hold the stalled batch armed after reading the frontier outranks the
	// frontier, as it does for the batch's own acknowledgements (noteAckPass).
	t.Run("behind a hold the failed batch armed, one above the frontier is held", func(t *testing.T) {
		events := acks(4)
		events[2].Height, events[3].Height = 90, 90
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 50}, candidate: events}
		dst := &batchRecordingDest{}
		dst.relayErr = fmt.Errorf("sign: %w", services.ErrSpendCapExceeded)
		notes := &ackNotes{}
		m := NewModule("eth->cosmos", "client-0", src, dst, &mockBuilder{},
			WithPacketFlush(0, 2), WithAckWatch(0, 0, nil, nil, notes.note, nil))

		captureLog(func() { m.flushOnce(context.Background(), src) })

		last := lastNotes(notes)
		for _, packet := range []string{"ack-1", "ack-2", "ack-3", "ack-4"} {
			if got := last[packet]; got != services.AckHeld {
				t.Errorf("%s: last note %d, want held", packet, got)
			}
		}
	})

	// The batch that stalls notes what is behind it before it returns, so
	// under the lock its pass ran in. Noted after the return, a live pass that
	// took the lock in between had its notes written over with this older
	// pass's (#643, fourth review). This checks the notes are written by the
	// time flushBatch returns; that it does not let the lock go and take it
	// again before them is held by flushBatch's code, not by this test.
	t.Run("the stalled batch notes the rest before it returns", func(t *testing.T) {
		events := acks(4)
		src := &listerSource{mockSource: mockSource{latest: 100}, candidate: events}
		dst := &batchRecordingDest{}
		dst.relayErr = errors.New("rpc down")
		notes := &ackNotes{}
		m := NewModule("eth->cosmos", "client-0", src, dst, &mockBuilder{},
			WithPacketFlush(0, 2), WithAckWatch(0, 0, nil, nil, notes.note, nil))

		var stalled bool
		captureLog(func() { _, _, stalled = m.flushBatch(context.Background(), events[:2], events[2:], 1, 2) })

		if !stalled {
			t.Fatal("the batch did not stall; the fixture is wrong")
		}
		last := lastNotes(notes)
		for _, packet := range []string{"ack-3", "ack-4"} {
			if got, ok := last[packet]; !ok || got != services.AckRelayFailing {
				t.Errorf("%s: last note %d (noted: %v) when the batch returned, want failing", packet, got, ok)
			}
		}
	})
}

// Every hold on the path reads "held", whether the pass met it armed or armed
// it, and a router pause leaves the stage as it was: it refused the receives,
// and the acknowledgements go out on the next pass (#643, second review).
func TestAckObserver_HoldsAndPauses(t *testing.T) {
	ack := chain.Event{Type: chain.AckPacket, Sequence: 7, Height: 21, Raw: []byte("pkt-7"), AckBytes: [][]byte{[]byte("ok")}}
	recv := chain.Event{Type: chain.SendPacket, Sequence: 8, Height: 21, Raw: []byte("pkt-8")}
	seen, held := services.AckSeen, services.AckHeld
	ackNotesOf := func(notes *ackNotes) []services.AckStage {
		var stages []services.AckStage
		for i, packet := range notes.packets {
			if packet == "pkt-7" {
				stages = append(stages, notes.stages[i])
			}
		}
		return stages
	}

	for name, arm := range map[string]func(m *Module){
		"source in permanent failure": func(m *Module) { m.sourceProbeAt = time.Now().Add(time.Hour) },
		"spending cap":                func(m *Module) { m.spendProbeAt = time.Now().Add(time.Hour) },
		"refused client update":       func(m *Module) { m.updateProbeAt = time.Now().Add(time.Hour) },
	} {
		t.Run("met armed: "+name, func(t *testing.T) {
			notes := &ackNotes{}
			m := NewModule("eth->cosmos", "client-0", &mockSource{latest: 100}, &mockDest{}, &mockBuilder{},
				WithAckWatch(0, 0, nil, nil, notes.note, nil))
			arm(m)

			captureLog(func() { m.handleBatch(context.Background(), []chain.Event{ack}) })

			if got := ackNotesOf(notes); !slices.Equal(got, []services.AckStage{seen, held}) {
				t.Fatalf("notes = %v, want seen then held", got)
			}
		})
	}

	for name, tc := range map[string]struct {
		src *mockSource
		dst *mockDest
	}{
		"source in permanent failure": {
			src: &mockSource{latest: 100, relayableErr: chain.Permanent(errors.New("bad source config"))},
			dst: &mockDest{},
		},
		"spending cap": {
			src: &mockSource{latest: 100},
			dst: &mockDest{relayErr: fmt.Errorf("sign: %w", services.ErrSpendCapExceeded)},
		},
		"refused client update": {
			src: &mockSource{latest: 100},
			dst: &mockDest{updateErr: fmt.Errorf("update reverted: %w", services.ErrPermanentRelayFailure)},
		},
	} {
		t.Run("armed by the pass: "+name, func(t *testing.T) {
			notes := &ackNotes{}
			m := NewModule("eth->cosmos", "client-0", tc.src, tc.dst, &mockBuilder{},
				WithAckWatch(0, 0, nil, nil, notes.note, nil))

			captureLog(func() { m.handleBatch(context.Background(), []chain.Event{ack}) })

			if got := ackNotesOf(notes); !slices.Equal(got, []services.AckStage{seen, held}) {
				t.Fatalf("notes = %v, want seen then held", got)
			}
		})
	}

	// A refusal for a pause that cannot be read holds nothing: the next pass
	// sends the receive and the acknowledgement together again, and is refused
	// again. That is a failing relay, not "no answer" (#643, third review).
	t.Run("router pause that cannot be read: failing", func(t *testing.T) {
		dst := &pausableRouterDest{paused: true, readErr: errors.New("rpc down")}
		notes := &ackNotes{}
		m := NewModule("eth->cosmos", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{},
			WithAckWatch(0, 0, nil, nil, notes.note, nil))

		captureLog(func() { m.handleBatch(context.Background(), []chain.Event{recv, ack}) })

		if got := ackNotesOf(notes); !slices.Equal(got, []services.AckStage{seen, services.AckRelayFailing}) {
			t.Fatalf("notes = %v, want seen then failing", got)
		}
	})

	// A client hold whose probe time has passed, on a destination that cannot
	// report its status, does not hold the pass (clientHeldOff), and must not
	// read as held either.
	t.Run("a client hold past its probe time is not held", func(t *testing.T) {
		notes := &ackNotes{}
		m := NewModule("eth->cosmos", "client-0", &mockSource{latest: 100}, &mockDest{relayErr: errors.New("rpc blip")}, &mockBuilder{},
			WithAckWatch(0, 0, nil, nil, notes.note, nil))
		m.clientInactive = true
		m.clientProbeAt = time.Now().Add(-time.Minute)

		captureLog(func() { m.handleBatch(context.Background(), []chain.Event{ack}) })

		if got := ackNotesOf(notes); !slices.Equal(got, []services.AckStage{seen, services.AckRelayFailing}) {
			t.Fatalf("notes = %v, want seen then failing: the pass went through the lapsed hold and failed", got)
		}
	})

	for name, onRelay := range map[string]func(int, []chain.RelayPacket) (int, error){
		"refused with EnforcedPause": func(int, []chain.RelayPacket) (int, error) { return 0, errPausedRevert },
		"reverted, the router reads paused": func(int, []chain.RelayPacket) (int, error) {
			return 0, chain.Permanent(errors.New("reverted without data"))
		},
	} {
		t.Run("router pause: "+name, func(t *testing.T) {
			// Not paused when the batch is cut, paused when the refusal is looked at.
			dst := &pausableRouterDest{readAnswers: []bool{false, true}, onRelay: onRelay}
			notes := &ackNotes{}
			m := NewModule("eth->cosmos", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{},
				WithAckWatch(0, 0, nil, nil, notes.note, nil))

			captureLog(func() { m.handleBatch(context.Background(), []chain.Event{recv, ack}) })

			if dst.reads != 2 {
				t.Fatalf("the pause was read %d time(s), want 2; the fixture is wrong", dst.reads)
			}
			if got := ackNotesOf(notes); !slices.Equal(got, []services.AckStage{seen, seen}) {
				t.Fatalf("notes = %v, want seen and no answer: the pause said nothing about the acknowledgement", got)
			}
		})
	}
}
