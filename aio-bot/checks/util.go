package checks

import (
	"fmt"
	"math/big"
	"strings"
	"time"
)

// human prints a duration rounded for a message: "2h20m", "45m", "30s".
func human(d time.Duration) string {
	neg := d < 0
	if neg {
		d = -d
	}
	var s string
	switch {
	case d >= time.Hour:
		s = d.Round(time.Minute).String()
		s = strings.TrimSuffix(s, "0s")
	case d >= time.Minute:
		s = d.Round(time.Second).String()
		if strings.HasSuffix(s, "m0s") {
			s = strings.TrimSuffix(s, "0s")
		}
	default:
		s = d.Round(time.Second).String()
	}
	if neg {
		return "-" + s
	}
	return s
}

// utc prints a time for a message.
func utc(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05 UTC")
}

// expiryFinding grades the time left before a client expires. label names
// the client in the daily summary: "SpectreClient", "ETH client".
func expiryFinding(key, what, label string, expiresAt, now time.Time, warn, crit time.Duration) Finding {
	left := expiresAt.Sub(now)
	msg := fmt.Sprintf("%s: %s of trust left (expires %s)", what, human(left), utc(expiresAt))
	switch {
	case left <= 0:
		return Finding{Key: key, Severity: CRIT, Message: fmt.Sprintf("%s: EXPIRED %s ago (at %s)", what, human(-left), utc(expiresAt))}
	case left <= crit:
		return Finding{Key: key, Severity: CRIT, Message: msg}
	case left <= warn:
		return Finding{Key: key, Severity: WARN, Message: msg}
	default:
		return Finding{Key: key, Severity: OK, Message: msg, Short: label + " trust " + human(left), ShortOrder: ShortTrust}
	}
}

var weiPerEth = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

// parseEther parses a decimal ETH amount ("0.05") into wei.
func parseEther(s string) (*big.Int, error) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	if !ok || r.Sign() < 0 {
		return nil, fmt.Errorf("%q is not a non-negative decimal", s)
	}
	r.Mul(r, new(big.Rat).SetInt(weiPerEth))
	if !r.IsInt() {
		return nil, fmt.Errorf("%q has more than 18 decimals", s)
	}
	return r.Num(), nil
}

// formatEther prints wei as ETH with up to 6 decimals.
func formatEther(wei *big.Int) string {
	r := new(big.Rat).SetFrac(wei, weiPerEth)
	s := r.FloatString(6)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "" || s == "-" {
		s = "0"
	}
	return s + " ETH"
}

// formatCoin prints a Cosmos balance in whole tokens when the base denom
// names its unit by the usual prefix, u = 10^-6 (uatom) or a = 10^-18 (ario):
// "1000 RIO", "12.5 ATOM". Any other denom prints as is: "42stake".
func formatCoin(amount *big.Int, denom string) string {
	if len(denom) < 3 || strings.ToLower(denom) != denom {
		return amount.String() + denom
	}
	exp := map[byte]int64{'u': 6, 'a': 18}[denom[0]]
	if exp == 0 {
		return amount.String() + denom
	}
	r := new(big.Rat).SetFrac(amount, new(big.Int).Exp(big.NewInt(10), big.NewInt(exp), nil))
	s := strings.TrimRight(strings.TrimRight(r.FloatString(6), "0"), ".")
	return s + " " + strings.ToUpper(denom[1:])
}

// parseWei parses a non-negative integer wei amount; empty means unset.
func parseWei(field, s string) (*big.Int, bool, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false, nil
	}
	v, ok := new(big.Int).SetString(s, 10)
	if !ok || v.Sign() < 0 {
		return nil, false, fmt.Errorf("%s: %q is not a non-negative integer (wei)", field, s)
	}
	return v, true, nil
}

func shortHash(h string) string {
	if len(h) <= 14 {
		return h
	}
	return h[:10] + "…" + h[len(h)-4:]
}

func seconds(n uint64) time.Duration {
	return time.Duration(n) * time.Second
}

// unixTime converts a unix timestamp in seconds.
func unixTime(s uint64) time.Time {
	return time.Unix(int64(s), 0).UTC()
}
