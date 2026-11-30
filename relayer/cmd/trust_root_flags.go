// The flags that select, pin and cross-check the block a new Cosmos light client
// is created from (#599 LC-12). create-clients-eth and genesis share them, so the
// values genesis prints for an own node are the values create-clients-eth checks.
package main

import (
	"encoding/hex"
	"fmt"
	"strings"

	"attestor/types/redact"

	"github.com/spf13/cobra"

	tendermintClient "relayer/client"
	"relayer/services"
)

// ethTrustRootCheckFromFlags reads --trusted-block-root and --witness-beacon, the
// flags that pin and cross-check the trust root of a new Ethereum light client on
// Cosmos.
func ethTrustRootCheckFromFlags(cmd *cobra.Command) (services.EthTrustRootCheck, error) {
	var check services.EthTrustRootCheck
	root, err := cmd.Flags().GetString(flagTrustedRoot)
	if err != nil {
		return check, fmt.Errorf("failed to get trusted block root: %w", err)
	}
	if root != "" {
		raw, err := hex.DecodeString(strings.TrimPrefix(root, "0x"))
		if err != nil || len(raw) != 32 {
			return check, fmt.Errorf("--%s %q is not a 32-byte hex block root", flagTrustedRoot, root)
		}
		check.TrustedBlockRoot = "0x" + hex.EncodeToString(raw)
	}
	if check.Witnesses, err = beaconWitnessesFromFlags(cmd); err != nil {
		return check, err
	}
	return check, nil
}

// refuseEthTrustRootFlagsWithL2 refuses --trusted-block-root and --witness-beacon
// on a run with --l2-config, which creates L2 clients only: the Ethereum client
// they check is not created, so they would check nothing.
func refuseEthTrustRootFlagsWithL2(trustRoot services.EthTrustRootCheck, l2Configs []string) error {
	if (trustRoot.TrustedBlockRoot != "" || len(trustRoot.Witnesses) != 0) && len(l2Configs) != 0 {
		return fmt.Errorf("--%s and --%s check the Ethereum client, which a run with --%s does not create",
			flagTrustedRoot, flagWitnessBeacon, flagL2Config)
	}
	return nil
}

// beaconWitnessesFromFlags reads --witness-beacon: other beacon APIs that must
// report the same trust root for a new Ethereum light client on Cosmos.
func beaconWitnessesFromFlags(cmd *cobra.Command) ([]services.BeaconWitness, error) {
	endpoints, err := cmd.Flags().GetStringArray(flagWitnessBeacon)
	if err != nil {
		return nil, fmt.Errorf("failed to get witness beacons: %w", err)
	}
	witnesses := make([]services.BeaconWitness, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if err := validateURL(endpoint, "--"+flagWitnessBeacon); err != nil {
			return nil, err
		}
		// An API key in the URL must not reach the errors that name a witness.
		witnesses = append(witnesses, services.BeaconWitness{Name: redact.URL(endpoint), URL: endpoint})
	}
	return witnesses, nil
}

func addCosmosTrustRootFlags(cmd *cobra.Command) {
	cmd.Flags().Int64(flagTrustedBlock, 0,
		"height of the trusted block, which every answering witness must hold; 0 selects the latest height the RPC "+
			"and every answering witness can serve")
	cmd.Flags().String(flagTrustedHash, "",
		"header hash (hex) of the trusted block, obtained from a source other than the RPC; requires --"+flagTrustedBlock)
	cmd.Flags().Uint32(flagUnbonding, 0,
		"expected staking unbonding period in seconds; 0 skips the check")
	cmd.Flags().StringArray(flagWitnessRPC, nil,
		"another Cosmos RPC that must report the same trusted block and unbonding period; repeatable. "+
			"One that reports another, or cannot serve the trusted block, stops the run; one that is down is skipped "+
			"with a warning")
}

// cosmosTrustRootCheckFromFlags reads the flags added by addCosmosTrustRootFlags
// and dials the witnesses. Dialing opens no connection: a witness that cannot be
// reached fails when it is first asked.
func cosmosTrustRootCheckFromFlags(cmd *cobra.Command) (tendermintClient.TrustRootCheck, error) {
	var check tendermintClient.TrustRootCheck
	var err error
	if check.Height, err = cmd.Flags().GetInt64(flagTrustedBlock); err != nil {
		return check, fmt.Errorf("failed to get trusted block: %w", err)
	}
	hashText, err := cmd.Flags().GetString(flagTrustedHash)
	if err != nil {
		return check, fmt.Errorf("failed to get trusted hash: %w", err)
	}
	if hashText != "" {
		if check.Hash, err = tendermintClient.ParseTrustedHash(hashText); err != nil {
			return check, err
		}
	}
	if check.UnbondingPeriod, err = cmd.Flags().GetUint32(flagUnbonding); err != nil {
		return check, fmt.Errorf("failed to get unbonding period: %w", err)
	}
	witnessEndpoints, err := cmd.Flags().GetStringArray(flagWitnessRPC)
	if err != nil {
		return check, fmt.Errorf("failed to get witness RPCs: %w", err)
	}
	for _, endpoint := range witnessEndpoints {
		// An RPC provider puts its API key in the URL: errors name the host only.
		name := redact.URL(endpoint)
		client, err := tendermintClient.DialCosmosRPC(endpoint, "/websocket", tendermintClient.DefaultRPCTimeout)
		if err != nil {
			return check, fmt.Errorf("witness %s: %w", name, err)
		}
		check.Witnesses = append(check.Witnesses, tendermintClient.TrustRootWitness{Name: name, Client: client})
	}
	if err := check.Validate(); err != nil {
		return check, err
	}
	return check, nil
}
