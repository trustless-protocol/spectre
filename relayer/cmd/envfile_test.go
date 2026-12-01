package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// unsetenv makes name absent for the rest of the test, and restores whatever it
// was afterwards, including a value loadEnvFile set.
func unsetenv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

func writeEnvFile(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "relayer.env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// probeRoot is the real command tree with one more command, which reads the
// environment as start does and records what it sees there when it runs.
func probeRoot(t *testing.T, names ...string) (*cobra.Command, *observer.ObservedLogs, *map[string]*string) {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	root := newRootCmd(zap.New(core))
	seen := map[string]*string{}
	root.AddCommand(readsEnvironment(&cobra.Command{
		Use: "probe",
		RunE: func(*cobra.Command, []string) error {
			for _, name := range names {
				if v, ok := os.LookupEnv(name); ok {
					seen[name] = &v
				} else {
					seen[name] = nil
				}
			}
			return nil
		},
	}))
	root.SetOut(&strings.Builder{})
	root.SetErr(&strings.Builder{})
	return root, logs, &seen
}

func TestApplyEnvFile_SetsOnlyWhatTheEnvironmentLacks(t *testing.T) {
	path := writeEnvFile(t, t.TempDir(), "# devnet\nB_KEY=from-file\nA_KEY=\"a value\"\nexport C_KEY=\nD_KEY=from-file\n")
	env := map[string]string{"B_KEY": "from-env", "D_KEY": ""}
	lookup := func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}
	setenv := func(name, value string) error {
		env[name] = value
		return nil
	}

	set, kept, err := applyEnvFile(path, lookup, setenv)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"A_KEY", "C_KEY"}; !reflect.DeepEqual(set, want) {
		t.Errorf("set = %v, want %v", set, want)
	}
	// D_KEY is set to the empty string: it is set, as godotenv.Load treats it
	if want := []string{"B_KEY", "D_KEY"}; !reflect.DeepEqual(kept, want) {
		t.Errorf("kept = %v, want %v", kept, want)
	}
	want := map[string]string{"A_KEY": "a value", "B_KEY": "from-env", "C_KEY": "", "D_KEY": ""}
	if !reflect.DeepEqual(env, want) {
		t.Errorf("environment = %v, want %v", env, want)
	}
}

func TestApplyEnvFile_MissingFileFailsAndSetsNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.env")
	setenv := func(name, value string) error {
		t.Errorf("setenv(%s) called for a file that does not exist", name)
		return nil
	}

	_, _, err := applyEnvFile(path, os.LookupEnv, setenv)
	if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want a not-exist error naming %s", err, path)
	}
}

// A file that cannot be read is reported with the reason: that error names the
// file, never its contents. Only a parse error has its message withheld.
func TestApplyEnvFile_ReadErrorIsReportedInFull(t *testing.T) {
	dir := t.TempDir()
	setenv := func(name, value string) error {
		t.Errorf("setenv(%s) called for a file that cannot be read", name)
		return nil
	}

	_, _, err := applyEnvFile(dir, os.LookupEnv, setenv)
	if !errors.Is(err, syscall.EISDIR) || !strings.Contains(err.Error(), dir) {
		t.Fatalf("err = %v, want the read error (is a directory) naming %s", err, dir)
	}
}

// godotenv quotes the file around a parse error, so its message would carry a key
// into the log main writes the error to.
func TestApplyEnvFile_ParseErrorDoesNotQuoteTheFile(t *testing.T) {
	const secret = "4f1d2c3b4a5968778695a4b3c2d1e0f0"
	for name, content := range map[string]string{
		"unterminated quote":         "ETH_PRIVATE_KEY=\"" + secret + "\n",
		"bad name before the secret": "BAD-NAME=x\nETH_PRIVATE_KEY=" + secret + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := writeEnvFile(t, t.TempDir(), content)
			// The guard is only worth something while the parser does quote the file
			if _, err := godotenv.Parse(strings.NewReader(content)); err == nil || !strings.Contains(err.Error(), secret) {
				t.Fatalf("godotenv.Parse error = %v; the parser no longer quotes the file, revisit this test", err)
			}
			setenv := func(name, value string) error {
				t.Errorf("setenv(%s) called for a file that does not parse", name)
				return nil
			}

			_, _, err := applyEnvFile(path, os.LookupEnv, setenv)
			if err == nil {
				t.Fatal("a malformed file was accepted")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("the error quotes the file: %v", err)
			}
			if !strings.Contains(err.Error(), path) {
				t.Fatalf("err = %v, want it to name %s", err, path)
			}
		})
	}
}

// Without --env-file nothing is read, not even a .env in the working directory:
// that file is what handed the sample keys to a deployment that forgot one
// variable (#613 9.2).
func TestRootCmd_ReadsNoFileWithoutTheFlag(t *testing.T) {
	const name = "SPECTRE_ENVFILE_TEST_KEY"
	unsetenv(t, name)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(name+"=sample\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	root, logs, seen := probeRoot(t, name)
	root.SetArgs([]string{"probe"})

	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if v := (*seen)[name]; v != nil {
		t.Fatalf("%s = %q came from ./.env without --env-file", name, *v)
	}
	// The warning also says that relayer/.env may hold sample keys: following its
	// advice from relayer/ can sign with them.
	warned := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessageSnippet("--env-file .env").
		FilterMessageSnippet("copied from relayer/.env.example, may hold devnet sample keys").Len()
	if warned != 1 {
		t.Fatalf("got %d warnings about the unread .env that name the sample keys, want 1: %v", warned, logs.All())
	}
}

// The warning explains why a command that reads the environment now fails asking
// for a key ./.env used to supply. The root, help, completion and status never
// read that file, so they stay quiet even where it exists.
func TestRootCmd_NoWarningWhereNothingReadsTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SPECTRE_ENVFILE_TEST_KEY=sample\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, args := range [][]string{
		{},
		{"help"},
		{"help", "start"},
		{"completion", "bash"},
		{"status", "--config", "absent.json"},
		{"status", "reactivate", "--config", "absent.json"},
	} {
		t.Run(strings.Join(append([]string{"relayer"}, args...), " "), func(t *testing.T) {
			root, logs, _ := probeRoot(t)
			root.SetArgs(args)

			_ = root.Execute() // status fails on the absent config, after the pre-run
			if n := logs.FilterMessageSnippet("--env-file .env").Len(); n != 0 {
				t.Fatalf("warned about the unread .env: %v", logs.All())
			}
		})
	}
}

// The commands marked as reading the environment are the ones that loaded ./.env
// themselves before --env-file (#613 9.2). status reads only its config and the
// running relayer's endpoint.
func TestRootCmd_MarksTheCommandsThatReadTheEnvironment(t *testing.T) {
	want := []string{
		"relayer create-clients-cosmos", "relayer create-clients-eth", "relayer genesis", "relayer start",
		"relayer submit-misbehaviour", "relayer update-client", "relayer update-eth-client",
	}
	var got []string
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			if _, ok := sub.Annotations[annotationReadsEnvironment]; ok {
				got = append(got, sub.CommandPath())
			}
			walk(sub)
		}
	}
	walk(newRootCmd(zap.NewNop()))
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("commands marked as reading the environment = %v, want %v", got, want)
	}
}

func TestRootCmd_NoWarningWithoutADotEnv(t *testing.T) {
	t.Chdir(t.TempDir())
	root, logs, _ := probeRoot(t)
	root.SetArgs([]string{"probe"})

	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if n := logs.Len(); n != 0 {
		t.Fatalf("logged %v, want nothing", logs.All())
	}
}

func TestRootCmd_EnvFileFillsWhatTheEnvironmentLacks(t *testing.T) {
	const fromFile, fromEnv = "SPECTRE_ENVFILE_TEST_FROM_FILE", "SPECTRE_ENVFILE_TEST_FROM_ENV"
	const fileSecret, envSecret = "file-secret-value", "env-secret-value"
	unsetenv(t, fromFile)
	t.Setenv(fromEnv, envSecret)
	path := writeEnvFile(t, t.TempDir(), fromFile+"="+fileSecret+"\n"+fromEnv+"=overridden\n")

	// The flag is persistent: before or after the command name
	for _, args := range [][]string{{"--env-file", path, "probe"}, {"probe", "--env-file=" + path}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			unsetenv(t, fromFile)
			root, logs, seen := probeRoot(t, fromFile, fromEnv)
			root.SetArgs(args)

			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			if v := (*seen)[fromFile]; v == nil || *v != fileSecret {
				t.Errorf("%s = %v, want the file's value", fromFile, v)
			}
			if v := (*seen)[fromEnv]; v == nil || *v != envSecret {
				t.Errorf("%s = %v, want the environment's value to win", fromEnv, v)
			}

			read := logs.FilterMessageSnippet("read variables from --env-file").All()
			if len(read) != 1 {
				t.Fatalf("got %d lines about the file, want 1: %v", len(read), logs.All())
			}
			fields := read[0].ContextMap()
			if got := fmt.Sprint(fields["set"]); got != "["+fromFile+"]" {
				t.Errorf("set = %s, want [%s]", got, fromFile)
			}
			if got := fmt.Sprint(fields["kept_from_environment"]); got != "["+fromEnv+"]" {
				t.Errorf("kept_from_environment = %s, want [%s]", got, fromEnv)
			}
			for _, entry := range logs.All() {
				line := entry.Message + fmt.Sprint(entry.ContextMap())
				if strings.Contains(line, fileSecret) || strings.Contains(line, envSecret) {
					t.Fatalf("a value reached the log: %s", line)
				}
			}
		})
	}
}

func TestRootCmd_UnreadableEnvFileFailsBeforeTheCommandRuns(t *testing.T) {
	root, _, seen := probeRoot(t, "SPECTRE_ENVFILE_TEST_KEY")
	root.SetArgs([]string{"--env-file", filepath.Join(t.TempDir(), "absent.env"), "probe"})

	if err := root.Execute(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Execute() = %v, want the file's not-exist error", err)
	}
	if len(*seen) != 0 {
		t.Fatal("the command ran without the file it was told to read")
	}
}

// Every command, nested ones included, takes the flag from the root, so none needs
// a file loader of its own.
func TestRootCmd_EveryCommandTakesEnvFile(t *testing.T) {
	var check func(*cobra.Command)
	count := 0
	check = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			if sub.InheritedFlags().Lookup(flagEnvFile) == nil {
				t.Errorf("%q does not take --%s", sub.CommandPath(), flagEnvFile)
			}
			if sub.PersistentPreRunE != nil || sub.PersistentPreRun != nil {
				t.Errorf("%q has its own persistent pre-run, which replaces the root's file loading",
					sub.CommandPath())
			}
			count++
			check(sub)
		}
	}
	check(newRootCmd(zap.NewNop()))
	if count < 8 {
		t.Fatalf("checked %d commands, want every command (start, the two create-clients, update-client, "+
			"update-eth-client, submit-misbehaviour, genesis, status...)", count)
	}
}

// No code in the relayer reads an env file by itself. A godotenv.Load in a command
// would bring back the silent read of ./.env this flag replaced (#613 9.2). Calls
// are found in the syntax tree, under whatever name the package is imported as.
func TestNoCodeLoadsAnEnvFileByItself(t *testing.T) {
	const godotenvPath = "github.com/joho/godotenv"
	readsFiles := map[string]bool{"Load": true, "Overload": true, "Read": true, "Exec": true}
	fset := token.NewFileSet()
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(src), godotenvPath) {
			return nil
		}
		file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		local := ""
		for _, imp := range file.Imports {
			if strings.Trim(imp.Path.Value, `"`) == godotenvPath {
				local = "godotenv"
				if imp.Name != nil {
					local = imp.Name.Name
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == local && readsFiles[sel.Sel.Name] {
				t.Errorf("%s calls godotenv.%s: read a file only through --%s (envfile.go)",
					fset.Position(call.Pos()), sel.Sel.Name, flagEnvFile)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
