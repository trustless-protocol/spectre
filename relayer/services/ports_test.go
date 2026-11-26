package services

import (
	"strings"
	"testing"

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
