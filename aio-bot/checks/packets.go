package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"aio-bot/chain"
)

func init() {
	Register("packet_stuck", func() Check {
		return &packetStuck{base: base{name: "packet_stuck", defaults: `{"max_age_seconds":1800}`}}
	})
	Register("packet_timeout_unrefunded", func() Check {
		return &packetTimeoutUnrefunded{base: base{name: "packet_timeout_unrefunded", defaults: `{"grace_seconds":600}`}}
	})
}

func packetKey(p chain.Packet) string {
	return fmt.Sprintf("%s/%d", p.Direction, p.Sequence)
}

func packetSent(p chain.Packet, now time.Time) string {
	if p.SentAtKnown {
		return fmt.Sprintf("sent %s ago (%s)", human(now.Sub(p.SentAt)), utc(p.SentAt))
	}
	return fmt.Sprintf("first seen %s ago (send event not found)", human(now.Sub(p.SentAt)))
}

// timedOut is a packet the destination never received whose timeout passed.
func timedOut(p chain.Packet, now time.Time, grace time.Duration) bool {
	return !p.Received && !p.Timeout.IsZero() && now.After(p.Timeout.Add(grace))
}

// packetStuck: a packet whose commitment is still on the source after
// max_age_seconds. A timed-out packet stays reported, its message saying so,
// until the source deletes the commitment: resolving it at the timeout would
// tell the operator "RESOLVED" for a packet still stuck.
// packet_timeout_unrefunded adds a CRIT after its grace, and may be off.
type packetStuck struct {
	base
	p struct {
		MaxAgeSeconds uint64 `json:"max_age_seconds"`
	}
}

func (c *packetStuck) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	if c.p.MaxAgeSeconds == 0 {
		return fmt.Errorf("packet_stuck: max_age_seconds must be positive")
	}
	return nil
}

func (c *packetStuck) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC, chain.CosmosRPC}
}

func (c *packetStuck) Run(ctx context.Context) []Finding {
	c.begin()
	packets, err := c.env.OpenPackets(ctx)
	if err != nil {
		return c.fail(err)
	}
	return stuckFindings(packets, c.env.Now(), seconds(c.p.MaxAgeSeconds))
}

func stuckFindings(packets []chain.Packet, now time.Time, maxAge time.Duration) []Finding {
	var out []Finding
	counts := map[string]int{}
	for _, p := range packets {
		counts[p.Direction]++
		if now.Sub(p.SentAt) <= maxAge {
			continue
		}
		stage := p.Stage()
		if timedOut(p, now, 0) {
			stage = fmt.Sprintf("timed out at %s, timeout not relayed yet", utc(p.Timeout))
		}
		out = append(out, Finding{Key: packetKey(p), Severity: WARN, Message: fmt.Sprintf(
			"%s packet %d %s: %s", p.Direction, p.Sequence, packetSent(p, now), stage)})
	}
	open := Finding{Key: "open", Severity: OK, Message: fmt.Sprintf(
		"open packets: %d %s, %d %s", counts[chain.CosmosToEth], chain.CosmosToEth, counts[chain.EthToCosmos], chain.EthToCosmos)}
	open.ShortOrder = ShortPackets
	switch n := len(packets); n {
	case 0:
		open.Short = "0 open packets"
	case 1:
		open.Short = "1 open packet (" + open.Message[len("open packets: "):] + ")"
	default:
		open.Short = fmt.Sprintf("%d open packets (%s)", n, open.Message[len("open packets: "):])
	}
	return append(out, open)
}

// packetTimeoutUnrefunded: a packet past its timeout (plus grace) that the
// destination never received, still committed on the source: the timeout was
// not relayed, so the sender's funds are not refunded.
type packetTimeoutUnrefunded struct {
	base
	p struct {
		GraceSeconds uint64 `json:"grace_seconds"`
	}
}

func (c *packetTimeoutUnrefunded) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	return DecodeParams(c, params, &c.p)
}

func (c *packetTimeoutUnrefunded) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC, chain.CosmosRPC}
}

func (c *packetTimeoutUnrefunded) Run(ctx context.Context) []Finding {
	c.begin()
	packets, err := c.env.OpenPackets(ctx)
	if err != nil {
		return c.fail(err)
	}
	now := c.env.Now()
	var out []Finding
	for _, p := range packets {
		if !timedOut(p, now, seconds(c.p.GraceSeconds)) {
			continue
		}
		out = append(out, Finding{Key: packetKey(p), Severity: CRIT, Message: fmt.Sprintf(
			"%s packet %d timed out at %s (%s ago) and is still committed on the source: refund not relayed, user funds stuck",
			p.Direction, p.Sequence, utc(p.Timeout), human(now.Sub(p.Timeout)))})
	}
	return out
}
