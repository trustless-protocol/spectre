package checks

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"aio-bot/chain"
	"aio-bot/config"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// The registry, alerts.example.json and both design tables must list the same
// checks with the same default params.
func TestRegistryMatchesExampleAndDesign(t *testing.T) {
	names := Names()
	if len(names) == 0 {
		t.Fatal("no check registered")
	}

	data, err := os.ReadFile("../alerts.example.json")
	if err != nil {
		t.Fatal(err)
	}
	var example struct {
		Checks map[string]map[string]json.RawMessage `json:"checks"`
	}
	if err := json.Unmarshal(data, &example); err != nil {
		t.Fatal(err)
	}
	var exampleNames []string
	for name := range example.Checks {
		exampleNames = append(exampleNames, name)
	}
	sort.Strings(exampleNames)
	if !reflect.DeepEqual(exampleNames, names) {
		t.Errorf("alerts.example.json checks = %v\nregistry = %v", exampleNames, names)
	}

	for _, c := range New() {
		entry, ok := example.Checks[c.Name()]
		if !ok {
			continue
		}
		delete(entry, "enabled")
		var defaults map[string]json.RawMessage
		if err := json.Unmarshal(c.Defaults(), &defaults); err != nil {
			t.Fatalf("%s: defaults: %v", c.Name(), err)
		}
		if !jsonEqual(t, entry, defaults) {
			t.Errorf("%s: alerts.example.json params %s, defaults %s", c.Name(), mustJSON(entry), c.Defaults())
		}
	}

	row := regexp.MustCompile("^\\| `([a-z_]+)` \\|")
	for _, doc := range []string{"../DESIGN.md", "../DESIGN_VIE.md"} {
		data, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		var docNames []string
		in := false
		for _, line := range strings.Split(string(data), "\n") {
			switch {
			case strings.HasPrefix(line, "### Checks"):
				in = true
			case strings.HasPrefix(line, "## "):
				in = false
			case in:
				if m := row.FindStringSubmatch(line); m != nil {
					docNames = append(docNames, m[1])
				}
			}
		}
		sort.Strings(docNames)
		if !reflect.DeepEqual(docNames, names) {
			t.Errorf("%s check table = %v\nregistry = %v", doc, docNames, names)
		}
	}
}

func jsonEqual(t *testing.T, a, b map[string]json.RawMessage) bool {
	t.Helper()
	norm := func(m map[string]json.RawMessage) map[string]any {
		out := map[string]any{}
		for k, v := range m {
			var x any
			if err := json.Unmarshal(v, &x); err != nil {
				t.Fatalf("%s: %v", k, err)
			}
			out[k] = x
		}
		return out
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Init reads no chain: with defaults every check starts or is skipped, and
// with both wallets set none that needs a wallet is skipped.
func TestEveryCheckInitsWithDefaults(t *testing.T) {
	env := &chain.Env{
		Cfg:    &config.Relayer{EthRPCURL: "http://127.0.0.1:1", TmRPCURL: "http://127.0.0.1:2", FetchTimeout: time.Second},
		Beacon: &chain.BeaconClient{URL: "http://127.0.0.1:3"},
		Wallet: config.RelayerAddrs{
			EthAddress:    "0x00000000000000000000000000000000000000a1",
			CosmosAddress: "cosmos1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5lzv7xu",
		},
	}
	// Skipped with defaults by design: a param that has no default.
	wantSkip := map[string]bool{"gas_above_cap": true, "prover_down": true, "relayer_down": true}
	for _, c := range New() {
		err := c.Init(env, nil)
		switch {
		case err == nil:
			if wantSkip[c.Name()] {
				t.Errorf("%s: started, want skipped with defaults", c.Name())
			}
		case errors.Is(err, ErrSkip):
			if !wantSkip[c.Name()] {
				t.Errorf("%s: skipped: %v", c.Name(), err)
			}
		default:
			t.Errorf("%s: %v", c.Name(), err)
		}
	}
}

func TestDecodeParams(t *testing.T) {
	c := &escrowRateLimit{base: base{name: "escrow_rate_limit", defaults: `{"warn_percent":80}`}}
	var p struct {
		WarnPercent uint64 `json:"warn_percent"`
	}
	if err := DecodeParams(c, json.RawMessage(`{"enabled":true}`), &p); err != nil || p.WarnPercent != 80 {
		t.Fatalf("defaults: %+v, %v", p, err)
	}
	if err := DecodeParams(c, json.RawMessage(`{"enabled":true,"warn_percent":95}`), &p); err != nil || p.WarnPercent != 95 {
		t.Fatalf("override: %+v, %v", p, err)
	}
	err := DecodeParams(c, json.RawMessage(`{"warn_procent":95}`), &p)
	if err == nil || !strings.Contains(err.Error(), "warn_procent") {
		t.Fatalf("typo not caught: %v", err)
	}
}

func TestExpiryFinding(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	warn, crit := 45*time.Minute, 15*time.Minute
	cases := []struct {
		left time.Duration
		want Severity
	}{
		{2 * time.Hour, OK},
		{45 * time.Minute, WARN},
		{16 * time.Minute, WARN},
		{15 * time.Minute, CRIT},
		{0, CRIT},
		{-time.Hour, CRIT},
	}
	for _, c := range cases {
		f := expiryFinding("k", "client", "X", now.Add(c.left), now, warn, crit)
		if f.Severity != c.want {
			t.Errorf("left %s: severity %s, want %s (%s)", c.left, f.Severity, c.want, f.Message)
		}
		// Only an OK finding feeds the summary's ✅ line; a firing one is an alert line.
		if (f.Short != "") != (c.want == OK) {
			t.Errorf("left %s: short %q", c.left, f.Short)
		}
	}
	if f := expiryFinding("k", "client", "X", now.Add(2*time.Hour+21*time.Minute), now, warn, crit); f.Short != "X trust 2h21m" || f.ShortOrder != ShortTrust {
		t.Errorf("short = %q", f.Short)
	}
	if f := expiryFinding("k", "client", "X", now.Add(-time.Hour), now, warn, crit); !strings.Contains(f.Message, "EXPIRED") {
		t.Errorf("expired message = %q", f.Message)
	}
}

func TestEther(t *testing.T) {
	wei, err := parseEther("0.05")
	if err != nil || wei.String() != "50000000000000000" {
		t.Fatalf("parseEther(0.05) = %v, %v", wei, err)
	}
	for _, bad := range []string{"", "-1", "abc", "0.0000000000000000001"} {
		if _, err := parseEther(bad); err == nil {
			t.Errorf("parseEther(%q) accepted", bad)
		}
	}
	cases := map[string]string{
		"0":                    "0 ETH",
		"50000000000000000":    "0.05 ETH",
		"1234567890000000000":  "1.234568 ETH",
		"12000000000000000000": "12 ETH",
	}
	for in, want := range cases {
		v, _ := new(big.Int).SetString(in, 10)
		if got := formatEther(v); got != want {
			t.Errorf("formatEther(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatCoin(t *testing.T) {
	cases := []struct{ amount, denom, want string }{
		{"999999999948100000000", "ario", "1000 RIO"},
		{"1234567890000000000", "ario", "1.234568 RIO"},
		{"12500000", "uatom", "12.5 ATOM"},
		{"0", "uatom", "0 ATOM"},
		{"42", "stake", "42stake"},
		{"42", "ua", "42ua"},
		{"42", "aXYZ", "42aXYZ"},
	}
	for _, c := range cases {
		v, _ := new(big.Int).SetString(c.amount, 10)
		if got := formatCoin(v, c.denom); got != c.want {
			t.Errorf("formatCoin(%s, %s) = %q, want %q", c.amount, c.denom, got, c.want)
		}
	}
}

func TestParseWei(t *testing.T) {
	if _, set, err := parseWei("f", " "); set || err != nil {
		t.Fatalf("empty: set=%v err=%v", set, err)
	}
	if v, set, err := parseWei("f", "1000"); !set || err != nil || v.Int64() != 1000 {
		t.Fatalf("1000: %v %v %v", v, set, err)
	}
	if _, _, err := parseWei("f", "1e9"); err == nil {
		t.Fatal("1e9 accepted")
	}
}

func TestOverPercent(t *testing.T) {
	cases := []struct {
		usage, limit int64
		pct          uint64
		want         bool
		wantPct      string
	}{
		{79, 100, 80, false, "79.0"},
		{80, 100, 80, true, "80.0"},
		{1, 3, 33, true, "33.3"},
		{100, 100, 100, true, "100.0"},
	}
	for _, c := range cases {
		pct, over := overPercent(big.NewInt(c.usage), big.NewInt(c.limit), c.pct)
		if over != c.want || pct != c.wantPct {
			t.Errorf("overPercent(%d, %d, %d) = %s, %v; want %s, %v", c.usage, c.limit, c.pct, pct, over, c.wantPct, c.want)
		}
	}
}

func TestHuman(t *testing.T) {
	cases := map[time.Duration]string{
		30 * time.Second:              "30s",
		45 * time.Minute:              "45m",
		2*time.Hour + 20*time.Minute:  "2h20m",
		-(15 * time.Minute):           "-15m",
		26*time.Hour + 90*time.Second: "26h2m",
	}
	for d, want := range cases {
		if got := human(d); got != want {
			t.Errorf("human(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestSkipWrapsErrSkip(t *testing.T) {
	err := Skip("no wallet")
	if !bytes.Contains([]byte(err.Error()), []byte("no wallet")) {
		t.Fatal(err)
	}
	if !isSkip(err) {
		t.Fatal("Skip does not wrap ErrSkip")
	}
}

func isSkip(err error) bool { return errors.Is(err, ErrSkip) }

func TestAdminDetail(t *testing.T) {
	router := common.HexToAddress("0x61c9a46e88904881102b8b6e241ec13a2b9cf6cb")
	relayer := common.HexToAddress("0x9031e31F3eD8659901C2ac16483055574d8c2cBE")
	names := map[common.Address]string{router: "router"}
	role := func(n uint64) common.Hash { return common.BigToHash(new(big.Int).SetUint64(n)) }
	sel := routerEvents.Methods["recvPacket"].ID
	data := make([]byte, 32)
	copy(data, sel)
	cases := []struct {
		log  types.Log
		want string
	}{
		{types.Log{Topics: []common.Hash{topicAMTargetFunction, common.BytesToHash(router.Bytes()), role(1)}, Data: data},
			": router.recvPacket needs RELAYER_ROLE (1)"},
		{types.Log{Topics: []common.Hash{topicAMRoleGranted, role(1), common.BytesToHash(relayer.Bytes())}},
			": RELAYER_ROLE (1) granted to " + relayer.Hex()},
		{types.Log{Topics: []common.Hash{topicAMRoleRevoked, role(math.MaxUint64), common.BytesToHash(relayer.Bytes())}},
			": PUBLIC_ROLE (18446744073709551615) revoked from " + relayer.Hex()},
		{types.Log{Topics: []common.Hash{chain.TopicRoleGranted, crypto.Keccak256Hash([]byte("PROOF_SUBMITTER_ROLE")), common.BytesToHash(relayer.Bytes()), {}}},
			": PROOF_SUBMITTER_ROLE granted to " + relayer.Hex()},
		{types.Log{Topics: []common.Hash{chain.TopicUpgraded, common.BytesToHash(relayer.Bytes())}},
			": implementation " + relayer.Hex()},
		{types.Log{Topics: []common.Hash{chain.TopicBucketSet, role(4)}, Data: common.BytesToHash(relayer.Bytes()).Bytes()},
			": bucket 4 verifier " + relayer.Hex()},
	}
	for _, c := range cases {
		if got := adminDetail(c.log, names); got != c.want {
			t.Errorf("adminDetail = %q, want %q", got, c.want)
		}
	}
	packed, err := routerEvents.Events["IBCAppAdded"].Inputs.NonIndexed().Pack("transfer", router)
	if err != nil {
		t.Fatal(err)
	}
	if got := adminDetail(types.Log{Topics: []common.Hash{chain.TopicIBCAppAdded}, Data: packed}, names); got != `: port "transfer" app `+router.Hex() {
		t.Errorf("IBCAppAdded detail = %q", got)
	}
}

// The SpectreClient expiry check must keep running while tm_rpc_url is down:
// that is when the relayer cannot refresh the client.
func TestSpectreExpiryNeedsOnlyEth(t *testing.T) {
	got := (&spectreClientExpiry{}).Needs()
	if !reflect.DeepEqual(got, []chain.Endpoint{chain.EthRPC}) {
		t.Fatalf("Needs = %v, want only %v", got, chain.EthRPC)
	}
}

// A stuck packet stays reported past its timeout, until the commitment is
// gone: a resolve at the timeout would read as "relayed".
func TestStuckFindingsKeepTimedOutPackets(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	maxAge := 30 * time.Minute
	packets := []chain.Packet{
		{Direction: chain.CosmosToEth, Sequence: 1, SentAt: now.Add(-10 * time.Minute), SentAtKnown: true},
		{Direction: chain.CosmosToEth, Sequence: 2, SentAt: now.Add(-40 * time.Minute), SentAtKnown: true,
			Timeout: now.Add(20 * time.Minute)},
		{Direction: chain.EthToCosmos, Sequence: 3, SentAt: now.Add(-2 * time.Hour), SentAtKnown: true,
			Timeout: now.Add(-time.Hour)},
		{Direction: chain.EthToCosmos, Sequence: 4, SentAt: now.Add(-2 * time.Hour), SentAtKnown: true,
			Timeout: now.Add(-time.Hour), Received: true},
	}
	byKey := map[string]Finding{}
	for _, f := range stuckFindings(packets, now, maxAge) {
		byKey[f.Key] = f
	}
	if _, ok := byKey[packetKey(packets[0])]; ok {
		t.Error("a packet younger than max_age fired")
	}
	if f := byKey[packetKey(packets[1])]; f.Severity != WARN || !strings.Contains(f.Message, "not received on the destination") {
		t.Errorf("stuck packet: %+v", f)
	}
	if f := byKey[packetKey(packets[2])]; f.Severity != WARN || !strings.Contains(f.Message, "timed out at 2026-12-22 11:00:00 UTC, timeout not relayed yet") {
		t.Errorf("timed-out packet: %+v", f)
	}
	if f := byKey[packetKey(packets[3])]; f.Severity != WARN || !strings.Contains(f.Message, "ack not back") {
		t.Errorf("received packet past its timeout: %+v", f)
	}
	if f := byKey["open"]; f.Severity != OK || f.Message != "open packets: 2 cosmos->eth, 2 eth->cosmos" ||
		f.Short != "4 open packets (2 cosmos->eth, 2 eth->cosmos)" || f.ShortOrder != ShortPackets {
		t.Errorf("open: %+v", f)
	}
	for n, want := range map[int]string{0: "0 open packets", 1: "1 open packet (1 cosmos->eth, 0 eth->cosmos)"} {
		f := stuckFindings(packets[:n], now, maxAge)
		if got := f[len(f)-1].Short; got != want {
			t.Errorf("%d packets: short %q, want %q", n, got, want)
		}
	}
}
