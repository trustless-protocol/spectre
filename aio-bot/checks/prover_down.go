package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"aio-bot/chain"

	"relayer/proverclient/proverpb"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func init() {
	Register("prover_down", func() Check {
		return &proverDown{base: base{name: "prover_down", defaults: `{"prover_addr":"","fails_before_alert":3}`}}
	})
}

// proverDown calls proverd's Info. Without the prover the relayer cannot
// update the SpectreClient, so Cosmos -> ETH stops and the client expires.
type proverDown struct {
	base
	p struct {
		ProverAddr       string `json:"prover_addr"`
		FailsBeforeAlert int    `json:"fails_before_alert"`
	}
	conn  *grpc.ClientConn
	fails int
}

func (c *proverDown) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	if c.p.FailsBeforeAlert < 1 {
		return fmt.Errorf("prover_down: fails_before_alert must be at least 1")
	}
	addr := strings.TrimSpace(c.p.ProverAddr)
	if addr == "" {
		return Skip("no prover_addr")
	}
	// Plaintext, as the relayer dials proverd (relayer/proverclient/client.go).
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("prover_down: prover_addr %q: %w", addr, err)
	}
	c.p.ProverAddr, c.conn = addr, conn
	return nil
}

func (c *proverDown) Needs() []chain.Endpoint { return nil }

func (c *proverDown) Run(ctx context.Context) []Finding {
	c.begin()
	cctx, cancel := c.env.Ctx(ctx)
	defer cancel()
	_, err := proverpb.NewProverServiceClient(c.conn).Info(cctx, &proverpb.InfoRequest{})
	if err == nil {
		c.fails = 0
		return nil
	}
	c.fails++
	if c.fails < c.p.FailsBeforeAlert {
		return nil
	}
	return []Finding{{Key: "prover", Severity: CRIT, Message: fmt.Sprintf(
		"prover %s is not answering Info (%d failed rounds in a row): %v; the SpectreClient cannot be updated",
		c.p.ProverAddr, c.fails, err)}}
}
