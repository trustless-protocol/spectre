package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// The relayer's own config struct cannot be imported (package main), so this
// test reads its example file: a renamed key the bot reads fails here.
func TestRelayerExampleConfigs(t *testing.T) {
	data, err := os.ReadFile("../../relayer/config.ethereum.example.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Modules []struct {
			Name   string                     `json:"name"`
			Config map[string]json.RawMessage `json:"config"`
		} `json:"modules"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	read := map[string][]string{
		"cosmos-to-eth": {"tm_rpc_url", "eth_rpc_url", "eth_ws_url", "ics26_address", "ics26_client_id",
			"cosmos_wasm_client_id", "spectre_client", "signature_verifier", "fetch_timeout", "router_deploy_block"},
		"eth-to-cosmos": {"eth_beacon_api_url"},
	}
	for _, m := range f.Modules {
		for _, key := range read[m.Name] {
			if _, ok := m.Config[key]; !ok {
				t.Errorf("relayer example module %s has no %s: renamed?", m.Name, key)
			}
		}
		delete(read, m.Name)
	}
	for name := range read {
		t.Errorf("relayer example has no module %s", name)
	}

	// create-clients fills the two client ids; with them the example parses.
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	c2e := raw["modules"].([]any)[0].(map[string]any)["config"].(map[string]any)
	c2e["cosmos_wasm_client_id"] = "08-wasm-1"
	c2e["spectre_client"] = "0x00000000000000000000000000000000000000aa"
	filled, _ := json.Marshal(raw)
	cfg, err := ParseRelayer(filled)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ICS26ClientID != "cosmoshub-1" || cfg.BeaconURL != "http://127.0.0.1:59717" ||
		cfg.FetchTimeout != 15*time.Second || cfg.EthWSURL == "" || cfg.SignatureVerifier == ([20]byte{}) {
		t.Errorf("parsed %+v", cfg)
	}
	if got := cfg.PathLabel(); got != "08-wasm-1 <-> cosmoshub-1" {
		t.Errorf("PathLabel = %q", got)
	}

	// The unfilled example is refused with the missing key named.
	if _, err := ParseRelayer(data); err == nil || !strings.Contains(err.Error(), "cosmos_wasm_client_id") {
		t.Errorf("unfilled example: %v", err)
	}
}

func TestRelayerL2OnlyConfigRefused(t *testing.T) {
	for _, name := range []string{"op", "base", "arbitrum"} {
		data, err := os.ReadFile("../../relayer/config." + name + ".example.json")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseRelayer(data); err == nil || !strings.Contains(err.Error(), "L1") {
			t.Errorf("%s example: %v, want the L1-only refusal", name, err)
		}
	}
}

const c2eModule = `{"tm_rpc_url":"http://h:26657/","eth_rpc_url":"https://e/v2/key","ics26_address":"0x00000000000000000000000000000000000000a1",
"ics26_client_id":"client-0","cosmos_wasm_client_id":"08-wasm-1","spectre_client":"0x00000000000000000000000000000000000000a2"}`

func TestParseRelayer(t *testing.T) {
	cases := []struct {
		name, json, wantErr string
	}{
		{"canonical plus L2 ignored", `{"modules":[
			{"name":"a","src_chain":"cosmos","dst_chain":"ethereum","config":` + c2eModule + `},
			{"name":"b","src_chain":"ethereum","dst_chain":"cosmos","config":{"eth_beacon_api_url":"http://b/"}},
			{"name":"c","src_chain":"cosmos","dst_chain":"opstack","config":{}}]}`, ""},
		{"legacy names", `{"modules":[
			{"name":"cosmos_to_eth","src_chain":"client-0","dst_chain":"08-wasm-1","config":` + c2eModule + `}]}`, ""},
		{"two L1 modules", `{"modules":[
			{"name":"a","src_chain":"cosmos","dst_chain":"ethereum","config":` + c2eModule + `},
			{"name":"b","src_chain":"cosmos","dst_chain":"ethereum","config":` + c2eModule + `}]}`, "more than one"},
		{"unknown module", `{"modules":[{"name":"x","src_chain":"a","dst_chain":"b","config":{}}]}`, "unrecognized"},
		{"no L1", `{"modules":[]}`, "L1"},
		{"bad address", `{"modules":[{"name":"a","src_chain":"cosmos","dst_chain":"ethereum","config":` +
			strings.Replace(c2eModule, "0x00000000000000000000000000000000000000a1", "0xnope", 1) + `}]}`, "ics26_address"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := ParseRelayer([]byte(c.json))
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.TmRPCURL != "http://h:26657" || cfg.ICS26ClientID != "client-0" || cfg.FetchTimeout != DefaultFetchTimeout {
				t.Errorf("parsed %+v", cfg)
			}
		})
	}
}

func TestParseAlerts(t *testing.T) {
	a, err := ParseAlerts(nil)
	if err != nil || a.Interval != time.Minute || a.Notify != DefaultNotify() || !a.Entry("anything").Enabled {
		t.Fatalf("defaults: %+v, %v", a, err)
	}

	a, err = ParseAlerts([]byte(`{"interval_seconds":30,"relayer":{"eth_address":"0x00000000000000000000000000000000000000a1"},
		"checks":{"paused":{"enabled":false},"packet_stuck":{"max_age_seconds":60}},
		"notify":{"slack":false,"daily_summary_utc":"23:30"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if a.Interval != 30*time.Second || a.Entry("paused").Enabled || !a.Entry("packet_stuck").Enabled ||
		a.Notify.Slack || !a.Notify.ResolvedMessage || a.Notify.DailySummaryUTC != "23:30" {
		t.Errorf("parsed %+v", a)
	}
	if h, m, _ := a.Notify.DailyAt(); h != 23 || m != 30 {
		t.Errorf("DailyAt = %d:%d", h, m)
	}
	if got := a.UnknownChecks([]string{"paused"}); len(got) != 1 || got[0] != "packet_stuck" {
		t.Errorf("UnknownChecks = %v", got)
	}

	for in, want := range map[string]string{
		`{"interval_seconds":5}`:                       "at least 10",
		`{"intervall_seconds":60}`:                     "intervall_seconds",
		`{"notify":{"slak":true}}`:                     "slak",
		`{"notify":{"daily_summary_utc":"8am"}}`:       "HH:MM",
		`{"relayer":{"eth_address":"0x12"}}`:           "eth_address",
		`{"relayer":{"cosmos_address":"cosmos1nope"}}`: "cosmos_address",
		`{"checks":{"paused":true}}`:                   "JSON object",
		`{"checks":{"paused":{"enabled":"yes"}}}`:      "enabled",
	} {
		if _, err := ParseAlerts([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseAlerts(%s) err = %v, want %q", in, err, want)
		}
	}
}

func TestLoadAlertsMissingFile(t *testing.T) {
	a, err := LoadAlerts(filepath.Join(t.TempDir(), "alerts.json"))
	if err != nil || !a.FromDefaults {
		t.Fatalf("%+v, %v", a, err)
	}
}

func TestEnvFileAndSlack(t *testing.T) {
	t.Setenv(EnvSlackAppToken, "")
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("SLACK_OAUTH_TOKEN=xoxb-file\nSLACK_CHANNELS= C1 , ,C2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvSlackOAuthToken, "xoxb-env") // the environment wins
	t.Setenv(EnvSlackChannels, "")
	os.Unsetenv(EnvSlackChannels)
	if err := LoadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	s, err := SlackFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if s.Token != "xoxb-env" || strings.Join(s.Channels, ",") != "C1,C2" {
		t.Errorf("slack = %+v", s)
	}

	t.Setenv(EnvSlackOAuthToken, "")
	t.Setenv(EnvSlackChannels, "")
	if _, err := SlackFromEnv(); err == nil || !strings.Contains(err.Error(), EnvSlackOAuthToken) || !strings.Contains(err.Error(), EnvSlackChannels) {
		t.Errorf("missing both: %v", err)
	}

	// The app token is optional, but a bot token there is refused at start.
	t.Setenv(EnvSlackOAuthToken, "xoxb-env")
	t.Setenv(EnvSlackChannels, "C1")
	t.Setenv(EnvSlackAppToken, "xoxb-wrong")
	if _, err := SlackFromEnv(); err == nil || !strings.Contains(err.Error(), EnvSlackAppToken) || strings.Contains(err.Error(), "xoxb-wrong") {
		t.Errorf("bot token as app token: %v", err)
	}
	t.Setenv(EnvSlackAppToken, " xapp-1 ")
	if s, err := SlackFromEnv(); err != nil || s.AppToken != "xapp-1" {
		t.Errorf("app token: %+v, %v", s, err)
	}
}

// alerts.example.json and both design docs show every notify option, at its
// default, and the docs' example is alerts.example.json.
func TestNotifyExampleAndDesign(t *testing.T) {
	data, err := os.ReadFile("../alerts.example.json")
	if err != nil {
		t.Fatal(err)
	}
	a, err := ParseAlerts(data)
	if err != nil {
		t.Fatal(err)
	}
	if a.Notify != DefaultNotify() {
		t.Errorf("alerts.example.json notify = %+v\ndefaults = %+v", a.Notify, DefaultNotify())
	}
	var keys []string
	typ := reflect.TypeOf(Notify{})
	for i := range typ.NumField() {
		keys = append(keys, strings.Split(typ.Field(i).Tag.Get("json"), ",")[0])
	}
	sort.Strings(keys)
	var example struct {
		Notify map[string]json.RawMessage `json:"notify"`
	}
	if err := json.Unmarshal(data, &example); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if _, ok := example.Notify[k]; !ok {
			t.Errorf("alerts.example.json notify has no %s", k)
		}
	}
	var want any
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}

	row := regexp.MustCompile("^\\| `([a-z_]+)` \\|")
	for _, doc := range []string{"../DESIGN.md", "../DESIGN_VIE.md"} {
		text, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		var rows []string
		var block []string
		section, inBlock, blocks := "", false, 0
		for _, line := range strings.Split(string(text), "\n") {
			switch {
			case strings.HasPrefix(line, "## "):
				section = line
			case section == "## Notify":
				if m := row.FindStringSubmatch(line); m != nil {
					rows = append(rows, m[1])
				}
			case strings.Contains(section, "alerts.json") && line == "```json":
				inBlock, blocks = true, blocks+1
			case inBlock && line == "```":
				inBlock = false
			case inBlock:
				block = append(block, line)
			}
		}
		sort.Strings(rows)
		if !reflect.DeepEqual(rows, keys) {
			t.Errorf("%s notify table = %v\nNotify = %v", doc, rows, keys)
		}
		var got any
		if err := json.Unmarshal([]byte(strings.Join(block, "\n")), &got); err != nil || blocks != 1 {
			t.Fatalf("%s: alerts.json example (%d blocks): %v", doc, blocks, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: alerts.json example differs from alerts.example.json", doc)
		}
	}
}
