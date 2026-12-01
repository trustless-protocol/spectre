package main

import (
	"fmt"
	"os"
	"sort"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
)

// flagEnvFile names a file of KEY=value lines to read variables from. Without it
// the relayer reads no file: every setting comes from the process environment.
//
// Every command used to call godotenv.Load(), which reads .env from the working
// directory and fills in each variable the environment lacks. relayer/.env, copied
// from relayer/.env.example, holds the public Kurtosis prefunded key and a devnet
// Cosmos key, so a deployment run from relayer/ that forgot one variable signed
// with a sample key, and nothing said so (#613 9.2). Reading a file is now
// something the operator asks for, once, on the command line.
const flagEnvFile = "env-file"

// annotationReadsEnvironment marks a command that reads variables a .env file
// could set: the commands that loaded ./.env themselves before --env-file. Only
// these warn about a ./.env they do not read. Nothing else (the root, help,
// completion, status) ever read that file, so the warning there is only noise.
const annotationReadsEnvironment = "relayer/reads-environment"

// readsEnvironment marks cmd with annotationReadsEnvironment and returns it.
func readsEnvironment(cmd *cobra.Command) *cobra.Command {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[annotationReadsEnvironment] = "true"
	return cmd
}

// registerEnvFileFlag declares --env-file on cmd and every command below it.
func registerEnvFileFlag(cmd *cobra.Command) {
	cmd.PersistentFlags().String(flagEnvFile, "",
		"read KEY=value lines from this file into the variables the environment does not set "+
			"(without it, no file is read; "+envLogLevel+" and "+envLogFormat+" are read before it, so not from it)")
}

// loadEnvFile applies the file --env-file names, before the command runs. The
// environment wins over the file, as it did with godotenv.Load, so a key exported
// for one process still overrides a file several processes share.
//
// It logs the names of the variables it set and of those the environment kept,
// never a value. A file that cannot be read or parsed fails the command: the
// operator asked for it, and carrying on without it would run on whatever the
// environment happens to hold.
//
// Without the flag it reads nothing. A command that reads the environment
// (readsEnvironment) then warns when the working directory has a .env file, which
// an earlier relayer would have read: the commands that need a key from it now
// fail asking for that key, and the warning says why. It also says that
// relayer/.env, copied from relayer/.env.example, holds devnet sample keys: run from
// relayer/, following the advice signs with them.
func loadEnvFile(cmd *cobra.Command, logger *zap.Logger) error {
	path, err := cmd.Flags().GetString(flagEnvFile)
	if err != nil {
		return fmt.Errorf("failed to get --%s: %w", flagEnvFile, err)
	}
	if path == "" {
		if _, readsEnv := cmd.Annotations[annotationReadsEnvironment]; readsEnv {
			if info, err := os.Stat(".env"); err == nil && info.Mode().IsRegular() {
				logger.Warn("the .env file in the working directory is not read; pass --" + flagEnvFile +
					" .env to read it (relayer/.env, copied from relayer/.env.example, holds devnet sample keys)")
			}
		}
		return nil
	}

	set, kept, err := applyEnvFile(path, os.LookupEnv, os.Setenv)
	if err != nil {
		return err
	}
	logger.Info("read variables from --"+flagEnvFile,
		zap.String("file", path), zap.Strings("set", set), zap.Strings("kept_from_environment", kept))
	return nil
}

// applyEnvFile sets each variable the file at path defines that lookup does not
// find, and returns the names it set and the names it left to the environment,
// both sorted. A variable set to the empty string counts as set, as it does for
// godotenv.Load.
//
// A read error is reported in full: it names the file, never its contents. A
// parse error is reported without the parser's message: godotenv quotes the file
// around the error ("near ...", "unterminated quoted value ..."), and this file
// holds private keys.
func applyEnvFile(
	path string,
	lookup func(string) (string, bool),
	setenv func(string, string) error,
) (set, kept []string, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("--%s: %w", flagEnvFile, err)
	}
	values, err := godotenv.UnmarshalBytes(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("--%s %s is not a file of KEY=value lines; "+
			"the parser's message is not shown because it quotes the file", flagEnvFile, path)
	}

	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := lookup(name); ok {
			kept = append(kept, name)
			continue
		}
		if err := setenv(name, values[name]); err != nil {
			return nil, nil, fmt.Errorf("--%s %s: set %s: %w", flagEnvFile, path, name, err)
		}
		set = append(set, name)
	}
	return set, kept, nil
}
