// The genesis command.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"
	"go.uber.org/zap"

	tendermintClient "relayer/client"
)

// Genesis generates the genesis state for a new client.
func Genesis(logger *zap.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "genesis",
		Short: "genesis",
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			// A .env file is optional, as for the other commands: whoever cross-checks a
			// trust root runs genesis against their own node, with TENDERMINT_RPC_URL set
			// in the environment (docs/runbooks/PRODUCTION_DEPLOYMENT.md, step 3).
			_ = godotenv.Load()
			tendermintRpcEndpoint := os.Getenv("TENDERMINT_RPC_URL")
			if tendermintRpcEndpoint == "" {
				return fmt.Errorf("TENDERMINT_RPC_URL is required, in the environment or in a .env file")
			}
			tendermintRpcClient, err := tendermintClient.DialCosmosRPC(tendermintRpcEndpoint, "/websocket", tendermintClient.DefaultRPCTimeout)
			if err != nil {
				return fmt.Errorf("failed to create RPC client: %w", err)
			}
			trustRoot, err := cosmosTrustRootCheckFromFlags(cmd)
			if err != nil {
				return err
			}
			trustingPeriod, err := cmd.Flags().GetUint32(flagTrustingPeriod)
			if err != nil {
				return fmt.Errorf("failed to get trusting period: %w", err)
			}
			trustLevel, err := cmd.Flags().GetString(flagTrustLevel)
			if err != nil {
				return fmt.Errorf("failed to get trust level from flag: %w", err)
			}
			proofType, err := cmd.Flags().GetString(flagProofType)
			if err != nil {
				return fmt.Errorf("failed to get proof type from flag: %w", err)
			}
			clockDrift, err := cmd.Flags().GetUint32(flagClockDrift)
			if err != nil {
				return fmt.Errorf("failed to get clock drift from flag: %w", err)
			}

			// The output carries TrustRoot: the values to record with a launch and give
			// ProductionVerify as PRODUCTION_LIGHT_CLIENTS (#599 LC-12).
			genesis, err := tendermintClient.GetGenesis(tendermintRpcClient, trustRoot, trustingPeriod, trustLevel, proofType, clockDrift)
			if err != nil {
				return fmt.Errorf("failed to get genesis: %w", err)
			}
			for _, warning := range genesis.TrustRoot.Warnings() {
				logger.Warn("genesis: " + warning)
			}

			outputType, err := cmd.Flags().GetString(flagOutput)
			if err != nil {
				return fmt.Errorf("failed to get output type from flag: %w", err)
			}

			data, err := json.Marshal(genesis)
			if err != nil {
				return fmt.Errorf("failed to marshal genesis state: %w", err)
			}

			switch outputType {
			case "json":
				fmt.Println(string(data))
			case "file":
				outputDir, err := cmd.Flags().GetString(flagOutputPath)
				if err != nil {
					return fmt.Errorf("failed to get output path from flag: %w", err)
				}
				if err := os.WriteFile(outputDir, data, 0o600); err != nil {
					return fmt.Errorf("failed to write genesis state to file: %w", err)
				}
			default:
				return fmt.Errorf("unsupported output type: %s, supported types are: json, file", outputType)
			}

			return nil
		},
	}
	cmd.Flags().String(flagProofType, "groth16", "the type of proof to use (groth16, plonk)")
	addCosmosTrustRootFlags(cmd)
	cmd.Flags().String(flagOutput, "json", "the output structure for the genesis state (json, file)")
	cmd.Flags().String(flagOutputPath, "./data/genesis.json", "the path to the output file for the genesis state")
	cmd.Flags().String(flagTrustLevel, "2/3", "the trust level for the genesis state (e.g., 2/3)")
	cmd.Flags().Uint32(flagTrustingPeriod, 0, "the trusting period for the genesis state")
	cmd.Flags().Uint32(flagClockDrift, tendermintClient.DefaultClockDrift, "allowed clock drift in seconds between proven consensus state and verifying chain time")
	return cmd
}
