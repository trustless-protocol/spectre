package services

import (
	"bytes"
	"context"
	"log"
	"sort"
	"strings"
	"testing"
	"time"

	"relayer/client"

	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
)

func portsPacket(ports ...[2]string) channeltypesv2.Packet {
	packet := channeltypesv2.Packet{Sequence: 1, SourceClient: "client-0", DestinationClient: "client-1"}
	for _, p := range ports {
		packet.Payloads = append(packet.Payloads, channeltypesv2.Payload{SourcePort: p[0], DestinationPort: p[1]})
	}
	return packet
}

// junkPort is the port addIBCApp(address) gives a permissionless app: its own
// address, in hex.
const junkPort = "0x5fbdb2315678afecb367f032d93f642f64180aa3"

func TestPortAllowlist(t *testing.T) {
	transfer := DefaultPortAllowlist()

	tests := []struct {
		name    string
		list    PortAllowlist
		packet  channeltypesv2.Packet
		refused string // "" means allowed; otherwise a fragment of the error
	}{
		{"an ICS20 packet relays", transfer, portsPacket([2]string{"transfer", "transfer"}), ""},
		{"a junk source port is refused", transfer, portsPacket([2]string{junkPort, "transfer"}), "source port"},
		// The mirror: a packet sent to a junk app makes the relayer pay for that
		// app's onRecvPacket.
		{"a junk destination port is refused", transfer, portsPacket([2]string{"transfer", junkPort}), "destination port"},
		{"one junk payload refuses the whole packet", transfer,
			portsPacket([2]string{"transfer", "transfer"}, [2]string{junkPort, "transfer"}), "source port"},
		{"a packet without a payload is refused", transfer, portsPacket(), "no payload"},
		{"the zero value allows nothing", PortAllowlist{}, portsPacket([2]string{"transfer", "transfer"}), "source port"},
	}
	// CheckSource governs what runs only the source app: tracking, timeouts,
	// acknowledgements. The destination port does not matter there.
	sourceTests := []struct {
		name    string
		packet  channeltypesv2.Packet
		refused string
	}{
		{"a transfer send aimed at a junk port is the source app's", portsPacket([2]string{"transfer", junkPort}), ""},
		{"a junk source is refused", portsPacket([2]string{junkPort, "transfer"}), "source port"},
		{"one junk source refuses the packet", portsPacket([2]string{"transfer", "transfer"}, [2]string{junkPort, "transfer"}), "source port"},
		{"a packet without a payload is refused", portsPacket(), "no payload"},
	}
	for _, tc := range sourceTests {
		t.Run("source: "+tc.name, func(t *testing.T) {
			err := transfer.CheckSource(tc.packet)
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("CheckSource = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("CheckSource = %v, want an error naming %q", err, tc.refused)
			}
		})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.list.Check(tc.packet)
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("Check = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("Check = %v, want an error naming %q", err, tc.refused)
			}
		})
	}
}

func TestNewPortAllowlist(t *testing.T) {
	t.Run("a configured port is allowed alongside transfer", func(t *testing.T) {
		list, err := NewPortAllowlist([]string{"transfer", junkPort})
		if err != nil {
			t.Fatalf("NewPortAllowlist: %v", err)
		}
		if err := list.Check(portsPacket([2]string{junkPort, "transfer"})); err != nil {
			t.Fatalf("Check = %v, want nil for a listed port", err)
		}
		if got := strings.Join(list.Ports(), ","); got != junkPort+",transfer" {
			t.Fatalf("Ports = %s, want them sorted", got)
		}
	})

	for _, bad := range [][]string{nil, {}, {""}, {"transfer", " transfer"}, {"transfer "}} {
		if _, err := NewPortAllowlist(bad); err == nil {
			t.Errorf("NewPortAllowlist(%q) = nil error, want a refusal", bad)
		}
	}

	// The router names a permissionless app's port with Strings.toHexString:
	// lowercase. The checksummed form would never match, so it is refused with
	// the form that does.
	checksummed := "0x5FbDB2315678afecb367f032d93F642f64180aa3"
	_, err := NewPortAllowlist([]string{"transfer", checksummed})
	if err == nil || !strings.Contains(err.Error(), junkPort) {
		t.Fatalf("NewPortAllowlist(checksummed address) = %v, want a refusal naming %q", err, junkPort)
	}
	if _, err := NewPortAllowlist([]string{"0X" + junkPort[2:]}); err == nil {
		t.Error("an address with a capital 0X prefix was accepted; the router writes 0x")
	}
	// Not an address: 41 hex digits, or a non-hex character. Left as written.
	for _, notAddress := range []string{"0x5FbDB2315678afecb367f032d93F642f64180aa3A", "0xZZbDB2315678afecb367f032d93F642f64180aa3", "Transfer"} {
		if _, err := NewPortAllowlist([]string{notAddress}); err != nil {
			t.Errorf("NewPortAllowlist(%q) = %v, want it accepted as written", notAddress, err)
		}
	}
	if _, err := NewPortAllowlist([]string{junkPort}); err != nil {
		t.Errorf("NewPortAllowlist(lowercase address) = %v, want nil", err)
	}
}

// A Services built without allowed_ports -- tests, one-shot commands -- must
// still be restricted to the default, not open to every port.
func TestServicesAllowedPorts(t *testing.T) {
	t.Run("an unset list keeps the default", func(t *testing.T) {
		svc := New(nil, nil, Config{})
		if err := svc.BatchBuilder.CheckPorts(portsPacket([2]string{"transfer", "transfer"})); err != nil {
			t.Fatalf("CheckPorts(transfer) = %v, want nil", err)
		}
		if err := svc.BatchBuilder.CheckPorts(portsPacket([2]string{junkPort, "transfer"})); err == nil {
			t.Fatal("CheckPorts(junk) = nil, want a refusal: the default is transfer only")
		}
	})

	t.Run("a configured list replaces the default", func(t *testing.T) {
		list, err := NewPortAllowlist([]string{"gmp"})
		if err != nil {
			t.Fatalf("NewPortAllowlist: %v", err)
		}
		cfg := DefaultConfig()
		cfg.BatchConfig.AllowedPorts = list
		svc, err := NewWithPendingState(nil, nil, cfg, t.TempDir())
		if err != nil {
			t.Fatalf("NewWithPendingState: %v", err)
		}
		if err := svc.BatchBuilder.CheckPorts(portsPacket([2]string{"gmp", "gmp"})); err != nil {
			t.Fatalf("CheckPorts(gmp) = %v, want nil", err)
		}
		if err := svc.BatchBuilder.CheckPorts(portsPacket([2]string{"transfer", "transfer"})); err == nil {
			t.Fatal("CheckPorts(transfer) = nil, want a refusal: the list replaces the default, it does not add to it")
		}
	})
}

// transferPayloads is the payload of a real ICS20 packet. A fixture that goes
// through tracking or a timeout scan needs one: allowed_ports refuses a packet
// without a payload, which no router lets anyone send anyway.
func transferPayloads() []channeltypesv2.Payload {
	return []channeltypesv2.Payload{{SourcePort: "transfer", DestinationPort: "transfer"}}
}

// #611: a send outside allowed_ports is never relayed, so a tracked one would
// expire and be timed out at the relayer's expense into the sender's own
// onTimeoutPacket. Every writer of a timeout tracker goes through trackSend.
func TestTrackSendRespectsAllowedPorts(t *testing.T) {
	svc := New(nil, nil, DefaultConfig())
	for _, tc := range []struct {
		name    string
		track   func(channeltypesv2.Packet) bool
		tracker *PendingPacketTracker
	}{
		{"cosmos", func(p channeltypesv2.Packet) bool { return svc.TrackCosmosPending(p, 1) }, svc.BatchBuilder.PendingTracker},
		{"l2", func(p channeltypesv2.Packet) bool { return svc.TrackL2Pending(p, 1) }, svc.BatchBuilder.L2PendingTracker},
		{"eth", func(p channeltypesv2.Packet) bool { return svc.BatchBuilder.TrackEthSend(p, 1) }, svc.BatchBuilder.EthPendingTracker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			junk := portsPacket([2]string{junkPort, "transfer"})
			junk.Sequence = 1
			if !tc.track(junk) {
				t.Fatal("track(junk) = false, want true: nothing to record is not a failed write")
			}
			if got := tc.tracker.Len(); got != 0 {
				t.Fatalf("tracker holds %d record(s) after a junk send, want 0", got)
			}
			transfer := portsPacket([2]string{"transfer", "transfer"})
			transfer.Sequence = 2
			if !tc.track(transfer) || tc.tracker.Len() != 1 {
				t.Fatalf("an ICS20 send was not tracked (len %d)", tc.tracker.Len())
			}
			// Not delivered, but its timeout runs the source app, which the
			// relayer serves: the user's refund depends on this record.
			aimed := portsPacket([2]string{"transfer", junkPort})
			aimed.Sequence = 3
			if !tc.track(aimed) || tc.tracker.Len() != 2 {
				t.Fatalf("a send aimed at a refused port was not tracked (len %d)", tc.tracker.Len())
			}
		})
	}
}

// A record written before the upgrade, or before allowed_ports was narrowed,
// must not be timed out either. It is skipped, not removed, and reported once.
func TestTimeoutScanSkipsRefusedRecords(t *testing.T) {
	expired := uint64(time.Now().Add(-time.Minute).Unix())
	junk := portsPacket([2]string{junkPort, "transfer"})
	junk.SourceClient, junk.Sequence, junk.TimeoutTimestamp = "eth-client-0", 1, expired
	transfer := portsPacket([2]string{"transfer", "transfer"})
	transfer.SourceClient, transfer.Sequence, transfer.TimeoutTimestamp = "eth-client-0", 2, expired
	// Its timeout runs only the source app, so the destination port is no reason
	// to withhold it.
	aimed := portsPacket([2]string{"transfer", junkPort})
	aimed.SourceClient, aimed.Sequence, aimed.TimeoutTimestamp = "eth-client-0", 3, expired

	tracker := NewPendingPacketTracker()
	// Straight into the tracker, as a pre-upgrade record would be: trackSend
	// would refuse it.
	tracker.Add(junk, 10)
	tracker.Add(transfer, 10)
	tracker.Add(aimed, 10)

	svc := New(nil, nil, DefaultConfig())
	var timedOut []uint64
	scan := func() {
		svc.scanForEVMTimeouts(context.Background(), evmTimeoutDeps{}, evmTimeoutScanOptions{
			tag:     "Eth",
			tracker: tracker,
			prepareTimeouts: func(context.Context, evmTimeoutDeps) (*client.LightBlock, bool) {
				return &client.LightBlock{}, true
			},
			hasPendingCommitment: func(context.Context, evmTimeoutDeps, channeltypesv2.Packet) (bool, error) {
				return true, nil
			},
			timeoutSend: func(_ context.Context, _ evmTimeoutDeps, p EthPacket, _ *client.LightBlock) timeoutSendOutcome {
				timedOut = append(timedOut, p.Packet.Sequence)
				return timeoutSent
			},
		})
	}

	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(original) })
	scan()
	scan()

	sort.Slice(timedOut, func(i, j int) bool { return timedOut[i] < timedOut[j] })
	if len(timedOut) != 2 || timedOut[0] != 2 || timedOut[1] != 3 {
		t.Fatalf("timed out %v, want the two packets from the transfer app (seq 2, 3)", timedOut)
	}
	if got := tracker.GetAll(); len(got) != 1 || got[0].Packet.Sequence != 1 {
		t.Fatalf("tracker = %v, want the junk record kept: a wrong list must not cost a refund", got)
	}
	if n := strings.Count(logs.String(), "not timing out"); n != 1 {
		t.Fatalf("skip reported %d times over two scans, want once:\n%s", n, logs.String())
	}

	// The record goes, and a re-created client's packet takes its sequence: a
	// different packet, so it is reported again, and the noted set holds only
	// what the tracker still holds.
	if err := tracker.RemovePacketIfCurrent(junk); err != nil {
		t.Fatal(err)
	}
	reused := junk
	reused.TimeoutTimestamp = expired - 1
	tracker.Add(reused, 11)
	scan()
	if n := strings.Count(logs.String(), "not timing out"); n != 2 {
		t.Fatalf("skip reported %d times, want twice: the packet reusing the sequence is another packet:\n%s", n, logs.String())
	}
	svc.BatchBuilder.refusedMtx.Lock()
	noted := len(svc.BatchBuilder.refusedNoted["Eth"])
	svc.BatchBuilder.refusedMtx.Unlock()
	if noted != 1 {
		t.Fatalf("noted %d refused record(s), want 1: the removed one must not stay", noted)
	}
}
