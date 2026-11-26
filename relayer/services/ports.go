package services

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"

	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
)

// defaultAllowedPort is what a config without allowed_ports gets: the ICS20
// port, the only IBC app this relayer serves out of the box. A constant, so no
// importer can change the default by appending to it.
const defaultAllowedPort = "transfer"

// PortAllowlist is the set of IBC ports this relayer relays packets for (#611).
//
// The router's addIBCApp(address) is permissionless, so anyone can register an
// app on Ethereum and send packets from it. Without this check the relayer pays
// to prove and submit those packets, and then pays again to deliver their
// acknowledgement or timeout into the sender's own callback, which can burn as
// much gas as it likes. The list decides which apps the relayer is willing to
// pay for; every other packet is left alone.
//
// Which port matters depends on which app the relayer's transaction runs.
// Delivering a packet (recv) runs the destination app, and its acknowledgement
// or timeout later runs the source app, so a receive needs both ports allowed
// (Check). An acknowledgement, a timeout, and tracking a send for its timeout
// run only the source app (ICS26Router: getIBCApp(payload.sourcePort)), so they
// need only the source port (CheckSource). Judging those by the destination
// port too would deny a send from an app this relayer serves its timeout
// refund, because it was aimed at a port the relayer does not deliver to.
//
// The zero value allows nothing. It is built once, before any goroutine reads
// it, and never changed, so it needs no lock.
type PortAllowlist struct {
	ports map[string]struct{}
}

// NewPortAllowlist builds the list from config. An empty list, or an entry that
// is empty or has surrounding spaces, is an error: it can only be a typo, and
// either reading of it (relay nothing, relay everything) is worse than refusing
// to start. So is an address written with capitals: a permissionless app's port
// is its address as the router's Strings.toHexString writes it, in lowercase
// hex, and the checksummed form a wallet shows would never match, leaving that
// app's sends refused and untracked.
func NewPortAllowlist(ports []string) (PortAllowlist, error) {
	if len(ports) == 0 {
		return PortAllowlist{}, errors.New("allowed_ports is empty; list at least one port (the ICS20 port is \"transfer\")")
	}
	set := make(map[string]struct{}, len(ports))
	for i, port := range ports {
		if port == "" || strings.TrimSpace(port) != port {
			return PortAllowlist{}, fmt.Errorf("allowed_ports[%d] = %q is not a port id", i, port)
		}
		if isHexAddress(port) && port != strings.ToLower(port) {
			return PortAllowlist{}, fmt.Errorf("allowed_ports[%d] = %q: a permissionless app's port is its address in lowercase hex; use %q",
				i, port, strings.ToLower(port))
		}
		set[port] = struct{}{}
	}
	return PortAllowlist{ports: set}, nil
}

// isHexAddress reports whether s is written as a 20-byte hex address, "0x"
// followed by 40 hex digits in either case.
func isHexAddress(s string) bool {
	if len(s) != 42 || (s[:2] != "0x" && s[:2] != "0X") {
		return false
	}
	for _, c := range s[2:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// DefaultPortAllowlist is the list a config without allowed_ports gets:
// ["transfer"].
func DefaultPortAllowlist() PortAllowlist {
	return PortAllowlist{ports: map[string]struct{}{defaultAllowedPort: {}}}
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

// Check returns nil when the packet may be delivered (recv): it has at least
// one payload and every payload's source and destination port is in the list.
// Otherwise the error names the first port it refused.
func (a PortAllowlist) Check(packet channeltypesv2.Packet) error {
	return a.check(packet, true)
}

// CheckSource returns nil when the packet's acknowledgement or timeout may be
// relayed, or the send tracked for its timeout: it has at least one payload and
// every payload's source port is in the list.
func (a PortAllowlist) CheckSource(packet channeltypesv2.Packet) error {
	return a.check(packet, false)
}

func (a PortAllowlist) check(packet channeltypesv2.Packet, destination bool) error {
	if len(packet.Payloads) == 0 {
		return errors.New("packet has no payload")
	}
	for _, payload := range packet.Payloads {
		if _, ok := a.ports[payload.SourcePort]; !ok {
			return fmt.Errorf("source port %q is not in allowed_ports", payload.SourcePort)
		}
		if _, ok := a.ports[payload.DestinationPort]; destination && !ok {
			return fmt.Errorf("destination port %q is not in allowed_ports", payload.DestinationPort)
		}
	}
	return nil
}

// trackSend records an outgoing packet in tracker so its timeout scanner can
// refund it -- unless allowed_ports refuses its source port. Such a send is
// never relayed, so it would expire, and the scanner would then submit its
// timeout at the relayer's expense into the sender's own onTimeoutPacket: the
// same drain as relaying it, through a different door. A send refused only for
// its destination port is still tracked: its timeout runs the source app, which
// this relayer serves, and refunds the user. Nothing to record is not a
// failure, so a refused packet reports true; false still means the durable
// write failed.
func (b *BatchBuilder) trackSend(tracker *PendingPacketTracker, packet channeltypesv2.Packet, blockNumber uint64) bool {
	if b.CheckSourcePorts(packet) != nil {
		return true
	}
	return tracker.Add(packet, blockNumber)
}

// TrackEthSend records an ETH-origin send for ScanEthTimeouts, subject to
// allowed_ports (see trackSend). The ETH subscriber and the EVM flush backstop
// track these sends themselves, outside the relay module and its filter, so
// they must come through here rather than call EthPendingTracker.Add.
func (b *BatchBuilder) TrackEthSend(packet channeltypesv2.Packet, blockNumber uint64) bool {
	return b.trackSend(b.EthPendingTracker, packet, blockNumber)
}

// allowedDue drops the due timeout records whose source port allowed_ports
// refuses. A timeout is a submission like any other, and on an EVM source it
// runs the junk app's onTimeoutPacket on the relayer's gas.
//
// New refused sends are never tracked (trackSend); this catches the records a
// tracker already held when the relayer was upgraded or allowed_ports narrowed.
// They are skipped, not removed: a list that left out a real port by mistake
// must not cost a user their refund, and fixing the config brings the record
// back. The scan runs every 30 seconds, so each skipped record is logged once,
// when it is first skipped (see noteRefusals).
func (b *BatchBuilder) allowedDue(pending []pendingPacketInfo, tag string) []pendingPacketInfo {
	kept := make([]pendingPacketInfo, 0, len(pending))
	var refused []refusedRecord
	for _, info := range pending {
		err := b.CheckSourcePorts(info.Packet)
		if err == nil {
			kept = append(kept, info)
			continue
		}
		refused = append(refused, refusedRecord{packet: info.Packet, reason: err})
	}
	for _, r := range b.noteRefusals(tag, refused) {
		log.Printf("[%sTimeoutScan] src=%s seq=%d: not timing out, %v; the record is kept",
			tag, r.packet.SourceClient, r.packet.Sequence, r.reason)
	}
	return kept
}

// refusedRecord is a due timeout record allowedDue skipped, with its reason.
type refusedRecord struct {
	packet channeltypesv2.Packet
	reason error
}

// noteRefusals replaces the set of records this scan skipped and returns the
// ones the previous scan of the same tracker did not, which are the ones to
// log. allowedDue never charges a skipped record a retry, so it is normally due
// on every scan and stays in the set; one that leaves the tracker leaves the
// set. A record still held back by a backoff from before it was refused is
// missing from the scans it sits out, so it is logged again when it returns:
// one line per backoff, not one per scan. Keyed by the packet commitment, so a
// re-created client's new packet at the same sequence is logged afresh. The
// scanners of one Services run on separate goroutines, hence the lock.
func (b *BatchBuilder) noteRefusals(tag string, refused []refusedRecord) []refusedRecord {
	current := make(map[string]struct{}, len(refused))
	var fresh []refusedRecord
	b.refusedMtx.Lock()
	defer b.refusedMtx.Unlock()
	previous := b.refusedNoted[tag]
	for _, r := range refused {
		key := fmt.Sprintf("%s/%d/%x", r.packet.SourceClient, r.packet.Sequence, channeltypesv2.CommitPacket(r.packet))
		current[key] = struct{}{}
		if _, seen := previous[key]; !seen {
			fresh = append(fresh, r)
		}
	}
	if b.refusedNoted == nil {
		b.refusedNoted = make(map[string]map[string]struct{})
	}
	b.refusedNoted[tag] = current
	return fresh
}
