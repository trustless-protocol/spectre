package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"relayer/services"
)

func trustRootCommand(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: "test"}
	addCosmosTrustRootFlags(cmd)
	if err := cmd.Flags().Parse(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	return cmd
}

func TestCosmosTrustRootCheckFromFlags(t *testing.T) {
	hash := strings.Repeat("ab", 32)

	check, err := cosmosTrustRootCheckFromFlags(trustRootCommand(t,
		"--"+flagTrustedBlock, "1234",
		"--"+flagTrustedHash, "0x"+hash,
		"--"+flagUnbonding, "1814400",
		"--"+flagWitnessRPC, "https://rpc.example.org/SECRET-KEY",
		"--"+flagWitnessRPC, "http://127.0.0.1:26657",
	))
	if err != nil {
		t.Fatalf("cosmosTrustRootCheckFromFlags: %v", err)
	}
	if check.Height != 1234 || !bytes.Equal(check.Hash, bytes.Repeat([]byte{0xab}, 32)) || check.UnbondingPeriod != 1814400 {
		t.Fatalf("check = height %d hash %x unbonding %d", check.Height, check.Hash, check.UnbondingPeriod)
	}
	if len(check.Witnesses) != 2 {
		t.Fatalf("%d witnesses, want 2", len(check.Witnesses))
	}
	for _, witness := range check.Witnesses {
		if witness.Client == nil {
			t.Fatalf("witness %s has no client", witness.Name)
		}
		// Errors name a witness: an API key in its URL must not reach them.
		if strings.Contains(witness.Name, "SECRET-KEY") {
			t.Fatalf("witness name %q carries the URL path", witness.Name)
		}
	}

	t.Run("a hash without its height is refused before anything is dialed", func(t *testing.T) {
		_, err := cosmosTrustRootCheckFromFlags(trustRootCommand(t, "--"+flagTrustedHash, hash))
		if err == nil || !strings.Contains(err.Error(), "needs the height") {
			t.Fatalf("err = %v; want the hash without a height refused", err)
		}
	})

	t.Run("a hash that is not 32 bytes of hex is refused", func(t *testing.T) {
		_, err := cosmosTrustRootCheckFromFlags(trustRootCommand(t, "--"+flagTrustedBlock, "5", "--"+flagTrustedHash, "abcd"))
		if err == nil || !strings.Contains(err.Error(), "is 2 bytes") {
			t.Fatalf("err = %v; want the short hash refused", err)
		}
	})

	t.Run("beacon witnesses are named by host only, and must be URLs", func(t *testing.T) {
		cmd := &cobra.Command{Use: "test"}
		cmd.Flags().StringArray(flagWitnessBeacon, nil, "")
		if err := cmd.Flags().Parse([]string{"--" + flagWitnessBeacon, "https://beacon.example.org/SECRET-KEY"}); err != nil {
			t.Fatal(err)
		}
		witnesses, err := beaconWitnessesFromFlags(cmd)
		if err != nil || len(witnesses) != 1 {
			t.Fatalf("witnesses = %+v, err = %v", witnesses, err)
		}
		if witnesses[0].URL != "https://beacon.example.org/SECRET-KEY" || strings.Contains(witnesses[0].Name, "SECRET-KEY") {
			t.Fatalf("witness = %+v; want the full URL to dial and the host alone as its name", witnesses[0])
		}

		bad := &cobra.Command{Use: "test"}
		bad.Flags().StringArray(flagWitnessBeacon, nil, "")
		if err := bad.Flags().Parse([]string{"--" + flagWitnessBeacon, "not a url"}); err != nil {
			t.Fatal(err)
		}
		if _, err := beaconWitnessesFromFlags(bad); err == nil {
			t.Fatal("a witness that is not a URL was accepted")
		}
	})

	t.Run("no flags is the unchecked devnet default", func(t *testing.T) {
		check, err := cosmosTrustRootCheckFromFlags(trustRootCommand(t))
		if err != nil || check.Height != 0 || len(check.Hash) != 0 || len(check.Witnesses) != 0 {
			t.Fatalf("check = %+v, err = %v; want the zero check", check, err)
		}
	})
}

func TestEthTrustRootCheckFromFlags(t *testing.T) {
	command := func(t *testing.T, args ...string) *cobra.Command {
		t.Helper()
		cmd := &cobra.Command{Use: "test"}
		cmd.Flags().String(flagTrustedRoot, "", "")
		cmd.Flags().StringArray(flagWitnessBeacon, nil, "")
		if err := cmd.Flags().Parse(args); err != nil {
			t.Fatalf("parse %v: %v", args, err)
		}
		return cmd
	}
	root := "0x" + strings.Repeat("ab", 32)

	for _, given := range []string{root, strings.TrimPrefix(root, "0x"), "0x" + strings.Repeat("AB", 32)} {
		check, err := ethTrustRootCheckFromFlags(command(t, "--"+flagTrustedRoot, given,
			"--"+flagWitnessBeacon, "https://beacon.example.org"))
		if err != nil || check.TrustedBlockRoot != root || len(check.Witnesses) != 1 {
			t.Fatalf("--%s %s: check = %+v, err = %v; want %s and one witness", flagTrustedRoot, given, check, err, root)
		}
	}

	for _, bad := range []string{"0xabcd", "0x" + strings.Repeat("zz", 32), root + "00"} {
		if _, err := ethTrustRootCheckFromFlags(command(t, "--"+flagTrustedRoot, bad)); err == nil ||
			!strings.Contains(err.Error(), "is not a 32-byte hex block root") {
			t.Fatalf("--%s %s: err = %v; want it refused", flagTrustedRoot, bad, err)
		}
	}

	check, err := ethTrustRootCheckFromFlags(command(t))
	if err != nil || check.TrustedBlockRoot != "" || len(check.Witnesses) != 0 {
		t.Fatalf("no flags: check = %+v, err = %v; want the zero check", check, err)
	}
}

func TestRefuseEthTrustRootFlagsWithL2(t *testing.T) {
	pinned := services.EthTrustRootCheck{TrustedBlockRoot: "0x" + strings.Repeat("ab", 32)}
	witnessed := services.EthTrustRootCheck{Witnesses: []services.BeaconWitness{{Name: "w", URL: "https://beacon.example.org"}}}
	l2 := []string{"op-l2-config.json"}
	for name, tc := range map[string]struct {
		check   services.EthTrustRootCheck
		l2      []string
		refused bool
	}{
		"a pin on an L2 run":                     {pinned, l2, true},
		"a witness on an L2 run":                 {witnessed, l2, true},
		"a pin on the Ethereum client's run":     {pinned, nil, false},
		"a witness on the Ethereum client's run": {witnessed, nil, false},
		"an L2 run without either":               {services.EthTrustRootCheck{}, l2, false},
	} {
		err := refuseEthTrustRootFlagsWithL2(tc.check, tc.l2)
		if tc.refused != (err != nil) {
			t.Errorf("%s: err = %v; want refused = %t", name, err, tc.refused)
		}
		if err != nil && !strings.Contains(err.Error(), "which a run with --"+flagL2Config+" does not create") {
			t.Errorf("%s: err = %v; want it to say why", name, err)
		}
	}
}
