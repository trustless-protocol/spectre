package grpcapi

import (
	"context"
	"net"
	"testing"
	"time"

	"aio-bot/checks"
	"aio-bot/engine"
	"aio-bot/grpcapi/aiobotpb"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type fixed engine.Snapshot

func (f fixed) Snapshot() engine.Snapshot { return engine.Snapshot(f) }

func dial(t *testing.T, src Source) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	Register(g, src)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestService(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	snap := engine.Snapshot{
		Version: "v1", ConfigPath: "relayer/config.json", ConfigSHA256: "ab", RelayPath: "08-wasm-1 <-> client-0",
		StartedAt: now.Add(-time.Hour), Rounds: 3, // LastRound zero: unset in the reply
		Checks: []engine.CheckView{
			{Name: "spectre_client_expiry", State: engine.StateFiring, Severity: "WARN", LastRun: now,
				Findings: []checks.Finding{{Key: "spectre", Severity: checks.WARN, Message: "40m left"}}},
			{Name: "prover_down", State: engine.StateSkipped, SkipReason: "no prover_addr"},
		},
		Alerts: []engine.AlertView{{Check: "spectre_client_expiry", Key: "spectre", Severity: "WARN", Message: "40m left", Since: now}},
	}
	conn := dial(t, fixed(snap))
	c := aiobotpb.NewAioBotServiceClient(conn)
	ctx := context.Background()

	st, err := c.Status(ctx, &aiobotpb.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if st.GetVersion() != "v1" || st.GetRelayPath() != "08-wasm-1 <-> client-0" || st.GetRounds() != 3 ||
		st.GetLastRound() != nil || len(st.GetChecks()) != 2 {
		t.Fatalf("status %v", st)
	}
	if f := st.GetChecks()[0].GetFindings(); len(f) != 1 || f[0].GetSeverity() != "WARN" {
		t.Fatalf("findings %v", f)
	}

	al, err := c.ListAlerts(ctx, &aiobotpb.ListAlertsRequest{})
	if err != nil || len(al.GetAlerts()) != 1 || al.GetAlerts()[0].GetLastSent() != nil ||
		!al.GetAlerts()[0].GetSince().AsTime().Equal(now) {
		t.Fatalf("alerts %v, %v", al, err)
	}

	cs, err := c.GetCheck(ctx, &aiobotpb.GetCheckRequest{Name: "prover_down"})
	if err != nil || cs.GetState() != "skipped" || cs.GetSkipReason() != "no prover_addr" {
		t.Fatalf("check %v, %v", cs, err)
	}
	if _, err := c.GetCheck(ctx, &aiobotpb.GetCheckRequest{Name: "nope"}); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown check: %v", err)
	}

	h, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{Service: "aiobot.v1.AioBotService"})
	if err != nil || h.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health %v, %v", h, err)
	}
}
