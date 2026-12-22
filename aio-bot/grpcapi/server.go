// Package grpcapi serves the bot's read-only query API (aiobot.v1), plus
// grpc.health.v1 and server reflection, so grpcurl works without the proto.
package grpcapi

import (
	"context"
	"fmt"
	"net"
	"time"

	"aio-bot/engine"
	"aio-bot/grpcapi/aiobotpb"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Source is what the server reports: the engine.
type Source interface {
	Snapshot() engine.Snapshot
}

// Server implements aiobot.v1.AioBotService.
type Server struct {
	aiobotpb.UnimplementedAioBotServiceServer
	src Source
}

// NewServer builds the service over src.
func NewServer(src Source) *Server { return &Server{src: src} }

// Register adds the service, health and reflection to g.
func Register(g *grpc.Server, src Source) {
	aiobotpb.RegisterAioBotServiceServer(g, NewServer(src))
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(aiobotpb.AioBotService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(g, hs)
	reflection.Register(g)
}

// Listen binds addr and serves in the background. stop ends the server.
func Listen(addr string, src Source) (bound net.Addr, stop func(), err error) {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("grpc listen %s: %w", addr, err)
	}
	g := grpc.NewServer()
	Register(g, src)
	go g.Serve(lis) //nolint:errcheck // Serve returns when stop runs
	return lis.Addr(), func() {
		done := make(chan struct{})
		go func() { g.GracefulStop(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			g.Stop()
		}
	}, nil
}

// Status returns the bot's info and every check.
func (s *Server) Status(context.Context, *aiobotpb.StatusRequest) (*aiobotpb.StatusResponse, error) {
	snap := s.src.Snapshot()
	resp := &aiobotpb.StatusResponse{
		Version:      snap.Version,
		ConfigPath:   snap.ConfigPath,
		ConfigSha256: snap.ConfigSHA256,
		RelayPath:    snap.RelayPath,
		StartedAt:    ts(snap.StartedAt),
		LastRound:    ts(snap.LastRound),
		Rounds:       snap.Rounds,
	}
	for _, c := range snap.Checks {
		resp.Checks = append(resp.Checks, checkPB(c))
	}
	return resp, nil
}

// ListAlerts returns the firing alerts.
func (s *Server) ListAlerts(context.Context, *aiobotpb.ListAlertsRequest) (*aiobotpb.ListAlertsResponse, error) {
	snap := s.src.Snapshot()
	resp := &aiobotpb.ListAlertsResponse{}
	for _, a := range snap.Alerts {
		resp.Alerts = append(resp.Alerts, &aiobotpb.Alert{
			Check:    a.Check,
			Key:      a.Key,
			Severity: a.Severity,
			Message:  a.Message,
			Since:    ts(a.Since),
			LastSent: ts(a.LastSent),
		})
	}
	return resp, nil
}

// GetCheck returns one check; NotFound for an unknown name.
func (s *Server) GetCheck(_ context.Context, req *aiobotpb.GetCheckRequest) (*aiobotpb.CheckStatus, error) {
	for _, c := range s.src.Snapshot().Checks {
		if c.Name == req.GetName() {
			return checkPB(c), nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "no check named %q", req.GetName())
}

func checkPB(c engine.CheckView) *aiobotpb.CheckStatus {
	out := &aiobotpb.CheckStatus{
		Name:       c.Name,
		State:      c.State,
		Severity:   c.Severity,
		LastRun:    ts(c.LastRun),
		SkipReason: c.SkipReason,
		Error:      c.Error,
	}
	for _, f := range c.Findings {
		out.Findings = append(out.Findings, &aiobotpb.Finding{
			Key: f.Key, Severity: f.Severity.String(), Message: f.Message, Once: f.Once,
		})
	}
	return out
}

func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}
