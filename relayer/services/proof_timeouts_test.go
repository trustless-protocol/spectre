package services

import (
	"strings"
	"testing"
	"time"
)

func TestDefaultProofTimeouts(t *testing.T) {
	d := DefaultProofTimeouts()
	if got, want := d.String(), "4=3m0s,8=4m0s,16=7m0s,15m0s"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	for bucket, want := range map[int]time.Duration{4: 3 * time.Minute, 8: 4 * time.Minute, 16: 7 * time.Minute,
		32: 15 * time.Minute, 128: 15 * time.Minute, 0: 15 * time.Minute} {
		if got := d.For(bucket); got != want {
			t.Errorf("For(%d) = %s, want %s", bucket, got, want)
		}
	}
	// The table handed out is a copy: changing it must not change the default.
	d.ByBucket[4] = time.Second
	if got := DefaultProofTimeouts().For(4); got != 3*time.Minute {
		t.Fatalf("default bucket 4 = %s after a caller edited its copy, want 3m0s", got)
	}
	if got := (ProofTimeouts{}).For(16); got != 7*time.Minute {
		t.Errorf("the zero value's bucket 16 = %s, want the default 7m0s", got)
	}
}

func TestParseProofTimeouts(t *testing.T) {
	min := time.Minute
	cases := []struct {
		value   string
		want    map[int]time.Duration // checked bucket by bucket, 0 = a bucket not listed
		wantErr string
	}{
		// A bare duration still means what it did when the flag took one: every bucket.
		{value: "30m", want: map[int]time.Duration{4: 30 * min, 16: 30 * min, 64: 30 * min, 0: 30 * min}},
		// One bucket changed, the others keep their defaults.
		{value: "16=8m", want: map[int]time.Duration{4: 3 * min, 8: 4 * min, 16: 8 * min, 32: 15 * min}},
		{value: "4=1m,30m", want: map[int]time.Duration{4: min, 8: 30 * min, 16: 30 * min, 128: 30 * min}},
		{value: " 4 = 1m , 64=20m ", want: map[int]time.Duration{4: min, 16: 7 * min, 64: 20 * min, 128: 15 * min}},
		// The default flag value reads back as the default table.
		{value: DefaultProofTimeouts().String(), want: map[int]time.Duration{4: 3 * min, 8: 4 * min, 16: 7 * min, 32: 15 * min}},

		{value: "", wantErr: "empty"},
		{value: "0", wantErr: "greater than 0"},
		{value: "-1s", wantErr: "greater than 0"},
		{value: "16=0s", wantErr: "greater than 0"},
		{value: "5=1m", wantErr: "bucket must be one of 4, 8, 16, 32, 64, 128"},
		{value: "x=1m", wantErr: "bucket must be one of"},
		{value: "4=1m,4=2m", wantErr: "given twice"},
		{value: "1m,2m", wantErr: "only one duration"},
		{value: "10", wantErr: "missing unit"},
		{value: "4=1m,", wantErr: `""`},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			got, err := ParseProofTimeouts(tc.value)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for bucket, want := range tc.want {
				if d := got.For(bucket); d != want {
					t.Errorf("For(%d) = %s, want %s", bucket, d, want)
				}
			}
			// What String writes, Parse reads back to the same table.
			again, err := ParseProofTimeouts(got.String())
			if err != nil || again.String() != got.String() {
				t.Fatalf("round trip of %q: %q, %v", got.String(), again.String(), err)
			}
		})
	}
}
