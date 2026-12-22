package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/ethereum/go-ethereum/common"
)

// DefaultIntervalSeconds is the round interval when alerts.json sets none.
const DefaultIntervalSeconds = 60

// Alerts is the bot's own alerts.json: which checks run, with what params, and
// how alerts are delivered. A missing file or entry means the default, which is
// everything on.
type Alerts struct {
	Path     string
	Interval time.Duration
	Relayer  RelayerAddrs
	Checks   map[string]CheckEntry
	Notify   Notify
	// FromDefaults is true when the file does not exist.
	FromDefaults bool
}

// RelayerAddrs are the relayer's wallet addresses. Several checks read them;
// they are set once here.
type RelayerAddrs struct {
	EthAddress    string `json:"eth_address"`
	CosmosAddress string `json:"cosmos_address"`
}

// CheckEntry is one check's entry: on or off, and its params as written (the
// check merges them over its own defaults).
type CheckEntry struct {
	Enabled bool
	Params  json.RawMessage
}

// Notify holds the delivery options. Every one is on by default.
type Notify struct {
	Slack                    bool   `json:"slack"`
	SlackMentions            bool   `json:"slack_mentions"`
	RepeatSeconds            uint64 `json:"repeat_seconds"`
	ResolvedMessage          bool   `json:"resolved_message"`
	MentionHereOnCrit        bool   `json:"mention_here_on_crit"`
	SuppressWhenEndpointDown bool   `json:"suppress_when_endpoint_down"`
	CheckErrorAlert          bool   `json:"check_error_alert"`
	StartupMessage           bool   `json:"startup_message"`
	DailySummary             bool   `json:"daily_summary"`
	DailySummaryUTC          string `json:"daily_summary_utc"`
}

// DefaultNotify is the notify block with nothing turned off.
func DefaultNotify() Notify {
	return Notify{
		Slack:                    true,
		SlackMentions:            true,
		RepeatSeconds:            7200,
		ResolvedMessage:          true,
		MentionHereOnCrit:        true,
		SuppressWhenEndpointDown: true,
		CheckErrorAlert:          true,
		StartupMessage:           true,
		DailySummary:             true,
		DailySummaryUTC:          "08:00",
	}
}

// DailyAt returns the hour and minute (UTC) of the daily summary.
func (n Notify) DailyAt() (hour, minute int, err error) {
	t, err := time.Parse("15:04", n.DailySummaryUTC)
	if err != nil {
		return 0, 0, fmt.Errorf("daily_summary_utc %q: want HH:MM", n.DailySummaryUTC)
	}
	return t.Hour(), t.Minute(), nil
}

type alertsFile struct {
	IntervalSeconds *uint64                    `json:"interval_seconds"`
	Relayer         RelayerAddrs               `json:"relayer"`
	Checks          map[string]json.RawMessage `json:"checks"`
	Notify          json.RawMessage            `json:"notify"`
}

// LoadAlerts reads alerts.json. A missing file is not an error: every check is
// on with its defaults.
func LoadAlerts(path string) (*Alerts, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		a, _ := ParseAlerts(nil)
		a.Path = path
		a.FromDefaults = true
		return a, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read alerts config: %w", err)
	}
	a, err := ParseAlerts(data)
	if err != nil {
		return nil, fmt.Errorf("alerts config %s: %w", path, err)
	}
	a.Path = path
	return a, nil
}

// ParseAlerts parses alerts.json strictly: an unknown key is an error, so a
// typo cannot silently leave something at its default.
func ParseAlerts(data []byte) (*Alerts, error) {
	a := &Alerts{
		Interval: DefaultIntervalSeconds * time.Second,
		Checks:   map[string]CheckEntry{},
		Notify:   DefaultNotify(),
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return a, nil
	}
	var f alertsFile
	if err := strictUnmarshal(data, &f); err != nil {
		return nil, err
	}
	if f.IntervalSeconds != nil {
		if *f.IntervalSeconds < 10 {
			return nil, fmt.Errorf("interval_seconds must be at least 10, got %d", *f.IntervalSeconds)
		}
		a.Interval = time.Duration(*f.IntervalSeconds) * time.Second
	}

	a.Relayer = RelayerAddrs{
		EthAddress:    strings.TrimSpace(f.Relayer.EthAddress),
		CosmosAddress: strings.TrimSpace(f.Relayer.CosmosAddress),
	}
	if a.Relayer.EthAddress != "" && !common.IsHexAddress(a.Relayer.EthAddress) {
		return nil, fmt.Errorf("relayer.eth_address %q is not a hex address", a.Relayer.EthAddress)
	}
	if a.Relayer.CosmosAddress != "" {
		if _, _, err := bech32.DecodeAndConvert(a.Relayer.CosmosAddress); err != nil {
			return nil, fmt.Errorf("relayer.cosmos_address %q: %w", a.Relayer.CosmosAddress, err)
		}
	}

	for name, raw := range f.Checks {
		entry, err := parseCheckEntry(raw)
		if err != nil {
			return nil, fmt.Errorf("checks.%s: %w", name, err)
		}
		a.Checks[name] = entry
	}

	if len(f.Notify) != 0 {
		if err := strictUnmarshal(f.Notify, &a.Notify); err != nil {
			return nil, fmt.Errorf("notify: %w", err)
		}
	}
	if _, _, err := a.Notify.DailyAt(); err != nil {
		return nil, fmt.Errorf("notify: %w", err)
	}
	return a, nil
}

func parseCheckEntry(raw json.RawMessage) (CheckEntry, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return CheckEntry{}, fmt.Errorf("want a JSON object")
	}
	entry := CheckEntry{Enabled: true, Params: raw}
	if en, ok := fields["enabled"]; ok {
		if err := json.Unmarshal(en, &entry.Enabled); err != nil {
			return CheckEntry{}, fmt.Errorf("enabled: want true or false")
		}
	}
	return entry, nil
}

// Entry returns a check's entry, or the default (on, no params) when absent.
func (a *Alerts) Entry(name string) CheckEntry {
	if e, ok := a.Checks[name]; ok {
		return e
	}
	return CheckEntry{Enabled: true}
}

// UnknownChecks lists the check names in alerts.json that are not in known.
func (a *Alerts) UnknownChecks(known []string) []string {
	set := make(map[string]bool, len(known))
	for _, k := range known {
		set[k] = true
	}
	var unknown []string
	for name := range a.Checks {
		if !set[name] {
			unknown = append(unknown, name)
		}
	}
	sort.Strings(unknown)
	return unknown
}

func strictUnmarshal(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	return nil
}
