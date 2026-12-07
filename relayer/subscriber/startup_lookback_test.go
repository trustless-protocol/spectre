package subscriber

import (
	"errors"
	"strings"
	"testing"
)

func TestParseStartupLookback(t *testing.T) {
	t.Parallel()

	const def = 256
	for _, tc := range []struct {
		name    string
		raw     string
		want    uint64
		refused bool
	}{
		{name: "unset is the default", raw: "", want: def},
		{name: "blank is the default", raw: "  ", want: def},
		{name: "all is the whole history", raw: "all", want: 0},
		{name: "all in any case, with spaces", raw: " ALL ", want: 0},
		{name: "a block count", raw: "5000", want: 5000},
		{name: "one block", raw: "1", want: 1},
		{name: "an unreadable value is the default", raw: "not-a-number", want: def},
		{name: "a negative value is the default", raw: "-1", want: def},
		// Refused, and read as the whole history by a caller that does not check.
		{name: "zero", raw: "0", want: 0, refused: true},
		{name: "zero with spaces", raw: " 0 ", want: 0, refused: true},
		{name: "zero written long", raw: "000", want: 0, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseStartupLookback(tc.raw, def)
			if got != tc.want {
				t.Errorf("parseStartupLookback(%q) = %d, want %d", tc.raw, got, tc.want)
			}
			if refused := errors.Is(err, errStartupLookbackZero); refused != tc.refused {
				t.Errorf("parseStartupLookback(%q) error = %v, want refused = %v", tc.raw, err, tc.refused)
			}
		})
	}
}

// The two sides read every value the same way: this is what #599 RLY-03 was about.
// 0 used to scan the whole history on Cosmos and nothing on Ethereum.
func TestStartupLookbackMeansTheSameOnBothSides(t *testing.T) {
	t.Parallel()

	const head = 1_000
	for _, tc := range []struct {
		raw          string
		wholeHistory bool
	}{
		{raw: "all", wholeHistory: true},
		{raw: "0", wholeHistory: true},
		{raw: "5000", wholeHistory: true}, // more than there is
		{raw: "", wholeHistory: false},
		{raw: "10", wholeHistory: false},
		{raw: "junk", wholeHistory: false},
	} {
		// The first Cosmos height is 1 and the first Ethereum block is 0.
		cosmosStart := cosmosStartupRecoveryStartHeight(head, cosmosStartupRecoveryLookbackBlocksFromEnv(tc.raw))
		ethStart := ethStartupRecoveryStartBlock(head, ethStartupRecoveryLookbackBlocksFromEnv(tc.raw))
		if got := cosmosStart == 1; got != tc.wholeHistory {
			t.Errorf("%q: Cosmos scan starts at %d, whole history = %v, want %v", tc.raw, cosmosStart, got, tc.wholeHistory)
		}
		if got := ethStart == 0; got != tc.wholeHistory {
			t.Errorf("%q: Ethereum scan starts at %d, whole history = %v, want %v", tc.raw, ethStart, got, tc.wholeHistory)
		}
	}
}

func TestValidateStartupLookbackEnv(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cosmos string
		eth    string
		want   []string // variables the error must name as refused; empty = no error
	}{
		{name: "both unset"},
		{name: "all and a count", cosmos: "all", eth: "1024"},
		{name: "unreadable values are not this check's business", cosmos: "junk", eth: "-5"},
		{name: "zero on Ethereum", eth: "0", want: []string{ethStartupRecoveryLookbackEnv + `="0"`}},
		{name: "zero on Cosmos", cosmos: "0", want: []string{cosmosStartupRecoveryLookbackEnv + `="0"`}},
		{
			name: "zero on both names both", cosmos: "0", eth: " 0 ",
			want: []string{cosmosStartupRecoveryLookbackEnv + `="0"`, ethStartupRecoveryLookbackEnv + `=" 0 "`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(cosmosStartupRecoveryLookbackEnv, tc.cosmos)
			t.Setenv(ethStartupRecoveryLookbackEnv, tc.eth)

			err := ValidateStartupLookbackEnv()
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, errStartupLookbackZero) {
				t.Fatalf("err = %v, want a refused zero", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error does not name %s:\n%v", want, err)
				}
			}
			if !strings.Contains(err.Error(), `"all"`) {
				t.Errorf("error does not say what to set instead:\n%v", err)
			}
		})
	}
}
