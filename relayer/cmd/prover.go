// Prover wiring: how a command reaches the prover service.
//
// The prover is its own process in its own repository (spectre-prover, cmd/proverd);
// the relayer only speaks to it over gRPC. A command that has to prove dials it once
// and waits for it to answer Info, so a mistyped address or a prover that is not
// running stops the command at startup, with the address in the message, instead of
// at the first client update, minutes later.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"relayer/proverclient"
	"relayer/services"
)

const (
	flagProverAddr = "prover-addr"
	envProverAddr  = "PROVER_ADDR"

	flagProverVKSHA256 = "prover-vk-sha256"
	envProverVKSHA256  = "PROVER_VK_SHA256"

	flagProofTimeout = "proof-timeout"
)

// proverDialBudget is how long a command waits for the prover to answer Info before it
// gives up. It must outlast a prover started alongside the relayer: proverd listens only
// once every bucket's keys are loaded. Measured with spectre-prover v0.2.0's proverd on an
// Apple M2 Pro (10 cores, 16 GB), from "loading" to "listening", 2 samples each: bucket 4
// alone 56.4 s and 56.8 s, buckets 4, 8 and 16 together 275.7 s and 274.7 s. Ten minutes
// is about twice the second, for a slower host. More buckets take longer still: start
// the prover first then. A wrong address is not hidden by the wait: every failed attempt
// is logged as it happens (proverclient.Client.waitForInfo). A variable so tests do not
// wait it out.
var proverDialBudget = 10 * time.Minute

// proverClient is what a command holds on to: the prover the services prove through,
// and the connection to close when the command is done.
type proverClient interface {
	services.Prover
	Close() error
}

// registerProverFlag declares --prover-addr and --prover-vk-sha256 on cmd.
func registerProverFlag(cmd *cobra.Command) {
	cmd.Flags().String(flagProverAddr, "",
		"address (host:port) of the spectre-prover gRPC service (or set "+envProverAddr+")")
	cmd.Flags().StringSlice(flagProverVKSHA256, nil,
		"expected sha256 of the prover's verifying key, N=<hex> per bucket, repeatable or comma-separated "+
			"(or set "+envProverVKSHA256+"). Take it from n{N}_verifying_key in the provenance.json of the build "+
			"whose Groth16Verifier_N{N} is deployed. A prover that differs, or serves an unpinned bucket, is refused")
}

// resolveVKPins returns --prover-vk-sha256, falling back to PROVER_VK_SHA256 (comma-
// separated). The flag wins over the variable. None set yields empty pins.
func resolveVKPins(cmd *cobra.Command) (proverclient.VKPins, error) {
	var entries []string
	source := envProverVKSHA256
	if cmd.Flags().Changed(flagProverVKSHA256) {
		v, err := cmd.Flags().GetStringSlice(flagProverVKSHA256)
		if err != nil {
			return nil, fmt.Errorf("get --%s: %w", flagProverVKSHA256, err)
		}
		entries, source = v, "--"+flagProverVKSHA256
	} else if v := strings.TrimSpace(os.Getenv(envProverVKSHA256)); v != "" {
		entries = strings.Split(v, ",")
	}
	pins, err := proverclient.ParseVKPins(entries)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return pins, nil
}

// resolveProverAddr returns --prover-addr, falling back to PROVER_ADDR: the flag wins
// over the variable, as it does everywhere else in this CLI. Empty means neither is set.
func resolveProverAddr(cmd *cobra.Command) string {
	if cmd.Flags().Changed(flagProverAddr) {
		if v, err := cmd.Flags().GetString(flagProverAddr); err == nil {
			return strings.TrimSpace(v)
		}
	}
	return strings.TrimSpace(os.Getenv(envProverAddr))
}

// checkProverAddr rejects an address written as a URL. The prover speaks gRPC, so the
// address is host:port. gRPC does not call "http://host:port" an error: it reports the
// target as unresolvable, which looks like "prover not up yet", so without this check a
// command retries something that can never work until the whole dial budget is spent.
//
// https:// is refused for a second reason. It reads as TLS, the client has none, and
// dropping the scheme quietly would send plaintext to a server the operator believes is
// protected. Schemes that are gRPC's own (dns:///, unix:///) are left alone.
func checkProverAddr(addr string) error {
	lower := strings.ToLower(addr)
	switch {
	case strings.HasPrefix(lower, "https://"):
		return fmt.Errorf("prover address %q: TLS is not supported yet, the relayer speaks plaintext gRPC. "+
			"Use host:port (for example %s) on a network you control", addr, addr[len("https://"):])
	case strings.HasPrefix(lower, "http://"):
		return fmt.Errorf("prover address %q is a URL: write host:port without the scheme (for example %s)",
			addr, strings.TrimRight(addr[len("http://"):], "/"))
	}
	return nil
}

// dialProver connects to the prover named by --prover-addr / PROVER_ADDR and waits,
// within proverDialBudget, for it to answer. With --prover-vk-sha256 / PROVER_VK_SHA256
// set it also refuses a prover whose verifying keys are not the pinned ones; without, it
// warns, because then nothing checks that the prover's keys pair with the deployed
// verifier. The caller closes the returned client.
func dialProver(ctx context.Context, cmd *cobra.Command, logger *zap.Logger) (proverClient, error) {
	addr := resolveProverAddr(cmd)
	if addr == "" {
		return nil, fmt.Errorf("prover address not set: pass --%s or set %s "+
			"(the prover is a separate process: run spectre-prover's proverd and point this at its listen address)",
			flagProverAddr, envProverAddr)
	}
	if err := checkProverAddr(addr); err != nil {
		return nil, err
	}
	pins, err := resolveVKPins(cmd)
	if err != nil {
		return nil, err
	}
	logger.Sugar().Infof("connecting to prover at %s", addr)
	dialCtx, cancel := context.WithTimeout(ctx, proverDialBudget)
	defer cancel()
	c, err := proverclient.Dial(dialCtx, addr, proverclient.WithVKPins(pins))
	if errors.Is(err, proverclient.ErrVKMismatch) {
		return nil, fmt.Errorf("refusing the prover at %s (pins from --%s / %s): %w",
			addr, flagProverVKSHA256, envProverVKSHA256, err)
	}
	if errors.Is(err, proverclient.ErrCurveMismatch) {
		return nil, fmt.Errorf("refusing the prover at %s: %w", addr, err)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to reach prover: %w", err)
	}
	if len(pins) == 0 {
		logger.Warn(fmt.Sprintf("the prover's verifying keys are not pinned (--%s / %s): a prover loaded with keys "+
			"from another setup is accepted, and every proof it makes reverts on-chain with ProofVerificationFailed(). "+
			"Compare the vk_sha256 logged above with n{N}_verifying_key in the provenance.json of the build whose "+
			"verifier is deployed, then pin it", flagProverVKSHA256, envProverVKSHA256))
	}
	return c, nil
}

// registerProofTimeoutFlag declares --proof-timeout on a command that proves. On start
// a proof that runs out of it is retried on the relay loop's cadence; its signal
// context alone is no bound, because it ends only at shutdown (#606 P1-3).
func registerProofTimeoutFlag(cmd *cobra.Command) {
	cmd.Flags().String(flagProofTimeout, services.DefaultProofTimeouts().String(),
		"how long to wait for each proof from the prover before giving up, by bucket: "+
			"16=8m changes one bucket, 30m sets every bucket, 4=1m,30m does both")
}

// proofTimeout reads --proof-timeout (services.ParseProofTimeouts). A budget of zero or
// less is refused: waiting without a bound is the hang the flag exists to prevent.
func proofTimeout(cmd *cobra.Command) (services.ProofTimeouts, error) {
	value, err := cmd.Flags().GetString(flagProofTimeout)
	if err != nil {
		return services.ProofTimeouts{}, fmt.Errorf("get --%s: %w", flagProofTimeout, err)
	}
	budgets, err := services.ParseProofTimeouts(value)
	if err != nil {
		return services.ProofTimeouts{}, fmt.Errorf("--%s: %w", flagProofTimeout, err)
	}
	return budgets, nil
}

// explainProofTimeout names the prover when a proof budget ran out, so the operator
// knows which process, on which host, to look at.
func explainProofTimeout(err error, cmd *cobra.Command) error {
	if err == nil || !errors.Is(err, services.ErrProofTimeout) {
		return err
	}
	return fmt.Errorf("the prover at %s delivered no proof in time: check that proverd is running and "+
		"reachable from this host, or raise that bucket in --%s: %w",
		resolveProverAddr(cmd), flagProofTimeout, err)
}
