package services

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
)

// DefaultAllowedPorts is what a config without allowed_ports gets: the ICS20
// port, the only IBC app this relayer serves out of the box.
var DefaultAllowedPorts = []string{"transfer"}

// PortAllowlist is the set of IBC ports this relayer relays packets for (#611).
//
// The router's addIBCApp(address) is permissionless, so anyone can register an
// app on Ethereum and send packets from it. Without this check the relayer pays
// to prove and submit those packets, and then pays again to deliver their
// acknowledgement or timeout into the sender's own callback, which can burn as
// much gas as it likes. The list decides which apps the relayer is willing to
// pay for; every other packet is left alone.
//
// Both ports of every payload are checked. The source port stops a junk app
// sending through this relayer; the destination port stops a packet aimed at a
// junk app, whose onRecvPacket would run on the relayer's gas just the same.
//
// The zero value allows nothing. It is built once, before any goroutine reads
// it, and never changed, so it needs no lock.
type PortAllowlist struct {
	ports map[string]struct{}
}

// NewPortAllowlist builds the list from config. An empty list, or an entry that
// is empty or has surrounding spaces, is an error: it can only be a typo, and
// either reading of it (relay nothing, relay everything) is worse than refusing
// to start.
func NewPortAllowlist(ports []string) (PortAllowlist, error) {
	if len(ports) == 0 {
		return PortAllowlist{}, errors.New("allowed_ports is empty; list at least one port (the ICS20 port is \"transfer\")")
	}
	set := make(map[string]struct{}, len(ports))
	for i, port := range ports {
		if port == "" || strings.TrimSpace(port) != port {
			return PortAllowlist{}, fmt.Errorf("allowed_ports[%d] = %q is not a port id", i, port)
		}
		set[port] = struct{}{}
	}
	return PortAllowlist{ports: set}, nil
}

// DefaultPortAllowlist is DefaultAllowedPorts as a PortAllowlist.
func DefaultPortAllowlist() PortAllowlist {
	list, err := NewPortAllowlist(DefaultAllowedPorts)
	if err != nil {
		panic(err) // DefaultAllowedPorts is a constant list; a failure here is a coding error
	}
	return list
}

// IsZero reports whether the list was never built.
func (a PortAllowlist) IsZero() bool { return a.ports == nil }

// Ports returns the allowed ports, sorted, for logs.
func (a PortAllowlist) Ports() []string {
	out := make([]string, 0, len(a.ports))
	for port := range a.ports {
		out = append(out, port)
	}
	sort.Strings(out)
	return out
}

// Check returns nil when the packet may be relayed: it has at least one payload
// and every payload's source and destination port is in the list. Otherwise the
// error names the first port it refused.
func (a PortAllowlist) Check(packet channeltypesv2.Packet) error {
	if len(packet.Payloads) == 0 {
		return errors.New("packet has no payload")
	}
	for _, payload := range packet.Payloads {
		if _, ok := a.ports[payload.SourcePort]; !ok {
			return fmt.Errorf("source port %q is not in allowed_ports", payload.SourcePort)
		}
		if _, ok := a.ports[payload.DestinationPort]; !ok {
			return fmt.Errorf("destination port %q is not in allowed_ports", payload.DestinationPort)
		}
	}
	return nil
}
