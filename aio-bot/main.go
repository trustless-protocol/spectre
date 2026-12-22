// Command aio-bot watches one Spectre relay path (Cosmos <-> Ethereum) and
// posts alerts to Slack. It only reads the chains and the relayer: it never
// signs or sends a transaction, and never reads a private key. See DESIGN.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"aio-bot/app/slack"
	"aio-bot/chain"
	"aio-bot/checks"
	"aio-bot/commands"
	"aio-bot/config"
	"aio-bot/engine"
	"aio-bot/grpcapi"
	"aio-bot/notify"

	"github.com/spf13/cobra"
)

// version is set at build time: go build -ldflags "-X main.version=v0.1.0".
var version = "dev"

// errFindings makes check exit 1: the run worked and found something.
var errFindings = errors.New("findings at WARN or above, or a check failed")

type flags struct {
	config    string
	alerts    string
	stateFile string
	envFile   string
	grpcAddr  string
}

func main() {
	f := &flags{}
	root := &cobra.Command{
		Use:           "aio-bot",
		Short:         "Watch one Spectre relay path and post alerts to Slack",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	pf := root.PersistentFlags()
	pf.StringVar(&f.config, "config", "relayer/config.json", "relayer config (read only)")
	pf.StringVar(&f.alerts, "alerts", "aio-bot/alerts.json", "alerts config; a missing file means every check on with its defaults")
	pf.StringVar(&f.stateFile, "state-file", "aio-bot/state.json", "state file (alerts, cursors)")
	pf.StringVar(&f.envFile, "env-file", "", "read env from this file; the environment wins over the file")

	run := &cobra.Command{
		Use:   "run",
		Short: "Run the main loop",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runMain(cmd.Context(), f) },
	}
	run.Flags().StringVar(&f.grpcAddr, "grpc-addr", "127.0.0.1:50070", "gRPC query server address; empty = off")

	check := &cobra.Command{
		Use:   "check",
		Short: "Run every check once and print the results; send and write nothing. Exit 1 on WARN/CRIT or a failed check",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runCheck(cmd.Context(), f, cmd.OutOrStdout()) },
	}
	notifyTest := &cobra.Command{
		Use:   "notify-test",
		Short: "Send one test message to every enabled app",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runNotifyTest(cmd.Context(), f, cmd.OutOrStdout()) },
	}
	root.AddCommand(run, check, notifyTest)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := root.ExecuteContext(ctx)
	stop()
	switch {
	case err == nil:
	case errors.Is(err, errFindings):
		os.Exit(1)
	default:
		fmt.Fprintln(os.Stderr, "aio-bot:", err)
		os.Exit(2)
	}
}

type setup struct {
	relayer  *config.Relayer
	alerts   *config.Alerts
	apps     []notify.App
	slack    *slack.App // nil when Slack is off
	appToken string     // SLACK_APP_TOKEN; empty = mentions get no reply
	log      *slog.Logger
}

// load reads the env file, the relayer config and alerts.json. withApps also
// builds the enabled apps, failing when one lacks its token or channels.
func load(f *flags, withApps bool) (*setup, error) {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if f.envFile != "" {
		if err := config.LoadEnvFile(f.envFile); err != nil {
			return nil, err
		}
	}
	rel, err := config.LoadRelayer(f.config)
	if err != nil {
		return nil, err
	}
	al, err := config.LoadAlerts(f.alerts)
	if err != nil {
		return nil, err
	}
	if al.FromDefaults {
		log.Info("no alerts config, every check on with its defaults", "path", f.alerts)
	}
	s := &setup{relayer: rel, alerts: al, log: log}
	if withApps && al.Notify.Slack {
		sc, err := config.SlackFromEnv()
		if err != nil {
			return nil, err
		}
		s.slack = slack.New(sc.Token, sc.Channels)
		s.appToken = sc.AppToken
		s.apps = append(s.apps, s.slack)
	}
	return s, nil
}

// mentionListener answers @mentions in Slack when notify.slack_mentions is on
// and SLACK_APP_TOKEN is set; nil otherwise.
func mentionListener(s *setup, eng *engine.Engine) *slack.Listener {
	switch {
	case s.slack == nil || !s.alerts.Notify.SlackMentions:
		return nil
	case s.appToken == "":
		s.log.Warn("notify.slack_mentions is on but SLACK_APP_TOKEN is not set: mentions of the bot get no reply")
		return nil
	}
	return slack.NewListener(s.slack, s.appToken, func(text string) notify.Message {
		return commands.Reply(eng.Snapshot(), text, time.Now())
	}, s.log)
}

func runMain(ctx context.Context, f *flags) error {
	s, err := load(f, true)
	if err != nil {
		return err
	}
	st, err := engine.LoadState(f.stateFile, false)
	if err != nil {
		return err
	}
	env, err := chain.NewEnv(s.relayer, s.alerts.Relayer, st)
	if err != nil {
		return err
	}
	defer env.Close()
	notifier := notify.New(s.log, s.apps...)
	if len(s.apps) == 0 {
		s.log.Warn("no app is on: alerts go to the log only")
	}
	eng, err := engine.New(engine.Options{
		Relayer:   s.relayer,
		Alerts:    s.alerts,
		State:     st,
		Env:       env,
		Notifier:  notifier,
		Log:       s.log,
		Version:   version,
		PathNames: env.PathNames,
	}, checks.New())
	if err != nil {
		return err
	}
	if f.grpcAddr != "" {
		addr, stopGRPC, err := grpcapi.Listen(f.grpcAddr, eng)
		if err != nil {
			return err
		}
		defer stopGRPC()
		s.log.Info("grpc query server", "addr", addr.String())
	}
	// The listener stops with the engine, also when Run fails at start.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mentions sync.WaitGroup
	listener := mentionListener(s, eng)
	if listener != nil {
		mentions.Add(1)
		go func() {
			defer mentions.Done()
			listener.Run(ctx)
		}()
	}
	s.log.Info("aio-bot started", "version", version, "path", s.relayer.PathLabel(),
		"config", s.relayer.Path, "interval", s.alerts.Interval, "apps", strings.Join(notifier.Apps(), ","),
		"slack_mentions", listener != nil)
	err = eng.Run(ctx)
	cancel()
	mentions.Wait()
	s.log.Info("aio-bot stopped")
	return err
}

func runCheck(ctx context.Context, f *flags, out io.Writer) error {
	s, err := load(f, false)
	if err != nil {
		return err
	}
	st, err := engine.LoadState(f.stateFile, true)
	if err != nil {
		return err
	}
	env, err := chain.NewEnv(s.relayer, s.alerts.Relayer, st)
	if err != nil {
		return err
	}
	defer env.Close()
	eng, err := engine.New(engine.Options{
		Relayer:   s.relayer,
		Alerts:    s.alerts,
		State:     st,
		Env:       env,
		Notifier:  notify.New(s.log),
		Log:       s.log,
		Version:   version,
		PathNames: env.PathNames,
		DryRun:    true,
	}, checks.New())
	if err != nil {
		return err
	}
	eng.Round(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if printCheck(out, eng.Snapshot()) {
		return errFindings
	}
	return nil
}

// printCheck prints one pass and reports whether anything is at WARN or
// above, or failed.
func printCheck(out io.Writer, snap engine.Snapshot) bool {
	fmt.Fprintf(out, "aio-bot check · %s\nclients %s\nconfig %s (sha256 %.12s)\n\n", snap.Label, snap.Clients, snap.ConfigPath, snap.ConfigSHA256)
	bad := false
	counts := map[string]int{}
	for _, c := range snap.Checks {
		counts[c.State]++
		worst := checks.OK
		for _, fd := range c.Findings {
			worst = max(worst, fd.Severity)
		}
		label := worst.String()
		switch c.State {
		case engine.StateError:
			label, bad = "ERR", true
		case engine.StateSkipped, engine.StateDisabled, engine.StateBlocked:
			label = "--"
		}
		if worst >= checks.WARN {
			bad = true
		}
		line := fmt.Sprintf("%-4s  %-26s %s", label, c.Name, c.State)
		switch {
		case c.SkipReason != "":
			line += ": " + c.SkipReason
		case c.Error != "":
			line += ": " + c.Error
		}
		fmt.Fprintln(out, line)
		for _, fd := range c.Findings {
			once := ""
			if fd.Once {
				once = " (once)"
			}
			fmt.Fprintf(out, "      %-4s %s%s\n", fd.Severity, fd.Message, once)
		}
	}
	fmt.Fprintf(out, "\n%d checks:", len(snap.Checks))
	for _, st := range []string{engine.StateOK, engine.StateFiring, engine.StateError, engine.StateBlocked, engine.StateSkipped, engine.StateDisabled} {
		if counts[st] > 0 {
			fmt.Fprintf(out, " %d %s", counts[st], st)
		}
	}
	fmt.Fprintln(out)
	return bad
}

func runNotifyTest(ctx context.Context, f *flags, out io.Writer) error {
	s, err := load(f, true)
	if err != nil {
		return err
	}
	if len(s.apps) == 0 {
		return errors.New("no app is on (notify.slack is false in the alerts config)")
	}
	n := notify.New(s.log, s.apps...)
	if err := n.Send(ctx, notify.Test(pathLabel(ctx, s))); err != nil {
		return err
	}
	fmt.Fprintf(out, "test message sent to %s\n", strings.Join(n.Apps(), ", "))
	return nil
}

// pathLabel names the two chains for the test message; when an RPC fails it
// falls back to the client ids, as the engine does.
func pathLabel(ctx context.Context, s *setup) string {
	env, err := chain.NewEnv(s.relayer, s.alerts.Relayer, nil)
	if err != nil {
		return s.relayer.PathLabel()
	}
	defer env.Close()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	names, err := env.PathNames(ctx)
	if err != nil {
		// The error can hold an RPC URL with its API key: keep it out.
		s.log.Warn("chain names not read (an RPC failed): the title shows the client ids")
	}
	return names.Label(s.relayer)
}
