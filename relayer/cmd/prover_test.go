package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"

	"relayer/proverclient"
	"relayer/proverclient/proverpb"
	"relayer/services"
)

// proverFlagCommand is a command carrying only the prover flag, the way each command
// that proves declares it.
func proverFlagCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "x"}
	registerProverFlag(cmd)
	return cmd
}

func TestResolveProverAddr(t *testing.T) {
	t.Run("the flag wins over the environment", func(t *testing.T) {
		t.Setenv(envProverAddr, "env:1")
		cmd := proverFlagCommand()
		if err := cmd.ParseFlags([]string{"--" + flagProverAddr, "flag:2"}); err != nil {
			t.Fatal(err)
		}
		if got := resolveProverAddr(cmd); got != "flag:2" {
			t.Fatalf("got %q, want the flag value", got)
		}
	})
	t.Run("the environment is the fallback", func(t *testing.T) {
		t.Setenv(envProverAddr, "  env:1 \n")
		if got := resolveProverAddr(proverFlagCommand()); got != "env:1" {
			t.Fatalf("got %q, want the trimmed environment value", got)
		}
	})
	t.Run("neither set is empty", func(t *testing.T) {
		t.Setenv(envProverAddr, "")
		if got := resolveProverAddr(proverFlagCommand()); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})
}

func TestDialProver_NoAddressSaysHowToSetOne(t *testing.T) {
	t.Setenv(envProverAddr, "")
	_, err := dialProver(context.Background(), proverFlagCommand(), zap.NewNop())
	if err == nil || !strings.Contains(err.Error(), "--"+flagProverAddr) || !strings.Contains(err.Error(), envProverAddr) {
		t.Fatalf("err = %v, want it to name both --%s and %s", err, flagProverAddr, envProverAddr)
	}
}

// The address was once written as a URL ("http://65.21.11.18:50060"). gRPC answered with an
// unresolvable-target error that looks like "not up yet", so the command retried for the whole
// dial budget. It must stop at once and say what to write instead.
func TestDialProver_AURLIsRefusedAtOnceWithTheFixSpelledOut(t *testing.T) {
	// A budget long enough that waiting it out would be caught by the elapsed-time check.
	previous := proverDialBudget
	proverDialBudget = 20 * time.Second
	t.Cleanup(func() { proverDialBudget = previous })

	cases := []struct {
		addr     string
		wantSubs []string
	}{
		{"http://65.21.11.18:50060", []string{"host:port", "65.21.11.18:50060"}},
		{"HTTP://65.21.11.18:50060/", []string{"host:port", "65.21.11.18:50060"}},
		// https:// must not be quietly turned into plaintext.
		{"https://65.21.11.18:50060", []string{"TLS is not supported", "65.21.11.18:50060"}},
	}
	for _, tc := range cases {
		t.Run(tc.addr, func(t *testing.T) {
			t.Setenv(envProverAddr, tc.addr)
			start := time.Now()
			_, err := dialProver(context.Background(), proverFlagCommand(), zap.NewNop())
			if err == nil {
				t.Fatal("a URL was accepted as a prover address")
			}
			for _, want := range tc.wantSubs {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to contain %q", err, want)
				}
			}
			if time.Since(start) > 2*time.Second {
				t.Errorf("took %s: a URL is a mistake to report, not a prover to wait for", time.Since(start))
			}
		})
	}
}

func TestCheckProverAddr_AcceptsWhatGRPCAccepts(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:50060", "65.21.11.18:50060", "prover.internal:50060", "[::1]:50060", "dns:///prover.internal:50060", "unix:///run/proverd.sock"} {
		if err := checkProverAddr(ok); err != nil {
			t.Errorf("checkProverAddr(%q) = %v, want nil", ok, err)
		}
	}
}

func TestDialProver_UnreachableNamesTheAddressAndGivesUp(t *testing.T) {
	previous := proverDialBudget
	proverDialBudget = 300 * time.Millisecond
	t.Cleanup(func() { proverDialBudget = previous })
	t.Setenv(envProverAddr, "127.0.0.1:1")

	start := time.Now()
	_, err := dialProver(context.Background(), proverFlagCommand(), zap.NewNop())
	if err == nil {
		t.Fatal("dialProver succeeded against an address nothing listens on")
	}
	if !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("err = %v, want the address in the message", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %s: the budget was not honoured", time.Since(start))
	}
}

// infoOnlyProver answers Info and nothing else. It reports the relayer's curve unless
// otherCurve is set, and then that one ("-" for a prover that reports none).
type infoOnlyProver struct {
	proverpb.UnimplementedProverServiceServer
	otherCurve string
}

func (p infoOnlyProver) Info(context.Context, *proverpb.InfoRequest) (*proverpb.InfoResponse, error) {
	curve := proverclient.Curve
	switch p.otherCurve {
	case "":
	case "-":
		curve = ""
	default:
		curve = p.otherCurve
	}
	return &proverpb.InfoResponse{
		Curve:   curve,
		Buckets: []*proverpb.BucketInfo{{Bucket: 4, VkSha256: make([]byte, 32)}},
	}, nil
}

func TestDialProver_ConnectsToARunningProver(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	proverpb.RegisterProverServiceServer(gs, infoOnlyProver{})
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	t.Setenv(envProverAddr, "")
	cmd := proverFlagCommand()
	if err := cmd.ParseFlags([]string{"--" + flagProverAddr, lis.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	p, err := dialProver(context.Background(), cmd, zap.NewNop())
	if err != nil {
		t.Fatalf("dialProver: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if got := p.MaxBucket(); got != 4 {
		t.Fatalf("MaxBucket = %d, want 4", got)
	}
}

// A config with a Cosmos-sourced path proves, so start must refuse to run without a prover
// address, and say so at startup rather than when the first client update needs a proof.
func TestStart_AProvingPathRequiresAProverAddress(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	// Endpoints on a port nothing listens on: the startup probes tolerate an address
	// that does not answer, while a local devnet on the default ports would answer
	// with its own chain id and fail validation before the prover is reached.
	config := `{"modules":[{"name":"cosmos_to_eth","src_chain":"cosmoshub-1","config":{` +
		`"tm_rpc_url":"http://127.0.0.1:1","eth_rpc_url":"http://127.0.0.1:1",` +
		`"ics26_address":"0x80741a37e3644612f0465145c9709a90b6d77ee3","ics26_client_id":"cosmoshub-1"}}]}`
	if err := os.WriteFile(configPath, []byte(config), configFilePerm); err != nil {
		t.Fatal(err)
	}
	const testKey = "a81f9eb900c02f35d28ec80d1da79dde52cc4cc37d6fbaef5768ab59f32cbfdd"
	t.Setenv("ETH_PRIVATE_KEY", testKey)
	t.Setenv("COSMOS_PRIVATE_KEY", testKey)
	t.Setenv("COSMOS_CHAIN_ID", "cosmoshub-1")
	setSpendingCaps(t)
	t.Setenv(envProverAddr, "")

	command := Start(zap.NewNop())
	command.SetArgs([]string{"--config", configPath})
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SilenceUsage = true

	err = command.Execute()
	if err == nil || !strings.Contains(err.Error(), "prover address not set") {
		t.Fatalf("start returned %v, want the prover-address error", err)
	}
}

// shortenProverDialBudget makes a command give up on an unreachable prover quickly, so a
// test that only needs the dial to fail does not wait out the production budget.
func shortenProverDialBudget(t *testing.T) {
	t.Helper()
	previous := proverDialBudget
	proverDialBudget = 300 * time.Millisecond
	t.Cleanup(func() { proverDialBudget = previous })
}

// ---- proof budget by bucket (#594 item 2, #606 P1-3) -------------------------

func TestProofTimeout_DefaultsToTheBucketTableAndRefusesNoBound(t *testing.T) {
	cases := []struct {
		args    []string
		want    string // the table read back, as ProofTimeouts.String writes it
		wantErr bool
	}{
		{args: nil, want: "4=3m0s,8=4m0s,16=7m0s,15m0s"},
		{args: []string{"--" + flagProofTimeout, "1h"}, want: "1h0m0s"},
		{args: []string{"--" + flagProofTimeout, "16=8m"}, want: "4=3m0s,8=4m0s,16=8m0s,15m0s"},
		{args: []string{"--" + flagProofTimeout, "0"}, wantErr: true},
		{args: []string{"--" + flagProofTimeout, "-1s"}, wantErr: true},
		{args: []string{"--" + flagProofTimeout, "16=0s"}, wantErr: true},
		{args: []string{"--" + flagProofTimeout, "5=1m"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd := &cobra.Command{Use: "x"}
			registerProofTimeoutFlag(cmd)
			if err := cmd.ParseFlags(tc.args); err != nil {
				t.Fatal(err)
			}
			got, err := proofTimeout(cmd)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "--"+flagProofTimeout) {
					t.Fatalf("accepted %v, or refused it without naming the flag: %v", tc.args, err)
				}
				return
			}
			if err != nil || got.String() != tc.want {
				t.Fatalf("got %s, %v; want %s", got, err, tc.want)
			}
		})
	}
}

// start is in the list since #606 P1-3: its relay loop waited on a proof until
// shutdown.
func TestProvingCommandsHaveAProofTimeout(t *testing.T) {
	for _, cmd := range []*cobra.Command{UpdateClient(zap.NewNop()), SubmitMisbehaviour(zap.NewNop()), Start(zap.NewNop())} {
		f := cmd.Flags().Lookup(flagProofTimeout)
		if f == nil {
			t.Errorf("%s has no --%s", cmd.Name(), flagProofTimeout)
			continue
		}
		if want := services.DefaultProofTimeouts().String(); f.DefValue != want {
			t.Errorf("%s --%s default = %s, want %s", cmd.Name(), flagProofTimeout, f.DefValue, want)
		}
	}
}

func TestExplainProofTimeout_NamesTheProver(t *testing.T) {
	t.Setenv(envProverAddr, "10.0.0.7:50060")
	cmd := proverFlagCommand()

	timedOut := fmt.Errorf("build update: %w", fmt.Errorf("%w (10m0s): %w", services.ErrProofTimeout, context.DeadlineExceeded))
	err := explainProofTimeout(timedOut, cmd)
	if !errors.Is(err, services.ErrProofTimeout) || !strings.Contains(err.Error(), "10.0.0.7:50060") ||
		!strings.Contains(err.Error(), "--"+flagProofTimeout) {
		t.Fatalf("err = %v, want the prover address and the flag, still wrapping ErrProofTimeout", err)
	}

	other := errors.New("rpc down")
	if got := explainProofTimeout(other, cmd); got != other {
		t.Fatalf("an unrelated error was rewritten: %v", got)
	}
	if explainProofTimeout(nil, cmd) != nil {
		t.Fatal("nil became an error")
	}
}

func TestWithSignalContext_ASignalCancelsTheCommandContext(t *testing.T) {
	cmd := &cobra.Command{Use: "x"}
	cmd.SetContext(context.Background())
	stop := withSignalContext(cmd)
	defer stop()

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cmd.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("SIGTERM did not cancel the command's context")
	}
}

// ---- verifying-key pins (#594 item 1) ----------------------------------------

func TestResolveVKPins(t *testing.T) {
	zero := strings.Repeat("00", 32)
	one := strings.Repeat("11", 32)
	t.Run("the flag wins over the environment", func(t *testing.T) {
		t.Setenv(envProverVKSHA256, "4="+one)
		cmd := proverFlagCommand()
		if err := cmd.ParseFlags([]string{"--" + flagProverVKSHA256, "4=" + zero}); err != nil {
			t.Fatal(err)
		}
		pins, err := resolveVKPins(cmd)
		if err != nil || pins[4] != [32]byte{} {
			t.Fatalf("pins = %x, %v; want the flag's zero digest", pins, err)
		}
	})
	t.Run("the environment is comma-separated", func(t *testing.T) {
		t.Setenv(envProverVKSHA256, " 4="+zero+", 8="+one+",")
		pins, err := resolveVKPins(proverFlagCommand())
		if err != nil || len(pins) != 2 {
			t.Fatalf("pins = %x, %v; want buckets 4 and 8", pins, err)
		}
	})
	t.Run("a malformed value names where it came from", func(t *testing.T) {
		t.Setenv(envProverVKSHA256, "4=nothex")
		if _, err := resolveVKPins(proverFlagCommand()); err == nil || !strings.Contains(err.Error(), envProverVKSHA256) {
			t.Fatalf("err = %v, want it to name %s", err, envProverVKSHA256)
		}
	})
	t.Run("neither set is no pins", func(t *testing.T) {
		t.Setenv(envProverVKSHA256, "")
		if pins, err := resolveVKPins(proverFlagCommand()); err != nil || len(pins) != 0 {
			t.Fatalf("pins = %x, %v; want none", pins, err)
		}
	})
}

// serveInfoOnlyProver starts infoOnlyProver (bucket 4, zero vk digest) on loopback.
func serveInfoOnlyProver(t *testing.T) string {
	t.Helper()
	return serveProver(t, infoOnlyProver{})
}

func serveProver(t *testing.T, p infoOnlyProver) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	proverpb.RegisterProverServiceServer(gs, p)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	return lis.Addr().String()
}

// The relayer does not start against a prover whose proofs its verifiers cannot check:
// one on BN254, or a proverd from before Info named the curve.
func TestDialProver_RefusesAProverOnAnotherCurve(t *testing.T) {
	for name, tc := range map[string]struct{ otherCurve, want string }{
		"another curve":     {"bn254", "proves on bn254"},
		"no curve reported": {"-", "does not report its curve"},
	} {
		t.Run(name, func(t *testing.T) {
			addr := serveProver(t, infoOnlyProver{otherCurve: tc.otherCurve})
			t.Setenv(envProverAddr, addr)
			t.Setenv(envProverVKSHA256, "")
			start := time.Now()
			_, err := dialProver(context.Background(), proverFlagCommand(), zap.NewNop())
			if !errors.Is(err, proverclient.ErrCurveMismatch) {
				t.Fatalf("err = %v, want ErrCurveMismatch", err)
			}
			for _, want := range []string{"refusing the prover at " + addr, tc.want, proverclient.Curve} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to contain %q", err, want)
				}
			}
			if time.Since(start) > 5*time.Second {
				t.Fatalf("took %s: a prover on another curve must be refused at once", time.Since(start))
			}
		})
	}
}

func TestDialProver_RefusesAProverWithAnotherKey(t *testing.T) {
	addr := serveInfoOnlyProver(t)
	t.Setenv(envProverAddr, addr)
	t.Setenv(envProverVKSHA256, "4="+strings.Repeat("11", 32))
	_, err := dialProver(context.Background(), proverFlagCommand(), zap.NewNop())
	if !errors.Is(err, proverclient.ErrVKMismatch) {
		t.Fatalf("err = %v, want ErrVKMismatch", err)
	}
	for _, want := range []string{addr, envProverVKSHA256, "ProofVerificationFailed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
}

func TestDialProver_AcceptsAPinnedProver(t *testing.T) {
	t.Setenv(envProverAddr, serveInfoOnlyProver(t))
	t.Setenv(envProverVKSHA256, "4="+strings.Repeat("00", 32))
	p, err := dialProver(context.Background(), proverFlagCommand(), zap.NewNop())
	if err != nil {
		t.Fatalf("dialProver: %v", err)
	}
	_ = p.Close()
}

func TestDialProver_WithoutPinsWarns(t *testing.T) {
	t.Setenv(envProverAddr, serveInfoOnlyProver(t))
	t.Setenv(envProverVKSHA256, "")
	core, logs := observer.New(zap.WarnLevel)
	p, err := dialProver(context.Background(), proverFlagCommand(), zap.New(core))
	if err != nil {
		t.Fatalf("dialProver: %v", err)
	}
	_ = p.Close()
	if logs.FilterMessageSnippet("not pinned").Len() != 1 {
		t.Fatalf("want one not-pinned warning, got %v", logs.All())
	}
}
