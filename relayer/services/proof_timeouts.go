package services

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"relayer/proverclient"
)

// ProofTimeouts is how long one proof may take, by bucket. A prove grows with the
// bucket: on the host measured below, N=16 took about 2.7 times as long as N=4, so one
// budget for every bucket is either far too long for the small ones or too short for
// the large ones.
//
// Each budget covers the whole wait, from submit to result, so it includes the time
// the job spends queued: proverd runs one prove at a time, and the batch, the expiry
// refresh and the periodic rotation can each have a job in its queue.
type ProofTimeouts struct {
	// ByBucket holds the buckets that have a budget of their own.
	ByBucket map[int]time.Duration
	// Other is the budget of every other bucket, and of a proof whose bucket is
	// unknown. <= 0 means DefaultProofTimeout.
	Other time.Duration
}

// DefaultProofTimeout is the budget of a bucket with no measured default (32 and up),
// and of a proof whose bucket is unknown. No proof that large has been timed: 15m was
// chosen without a measurement, above N=16's 7m.
const DefaultProofTimeout = 15 * time.Minute

// defaultProofTimeouts is what DefaultProofTimeouts returns, a variable so tests do not
// wait it out.
//
// Measured with BenchmarkProve of spectre-prover v0.2.0 (BLS12-381) on an Apple M2 Pro
// (10 cores, 16 GB), a full bucket of real signers, prove plus local verify, 5 samples
// each, keys for 4, 8 and 16 loaded together as proverd loads them: N=4 5.4-6.0 s, N=8
// 8.7-9.3 s, N=16 15.0-15.5 s. The same benchmark on the BN254 release (v0.1.0), the
// same day on the same host: 3.5-3.6 s, 5.7-5.9 s, 9.5-9.7 s.
//
// Each budget is at least twenty times the slowest sample: 26 to 30 times. The table
// is the one the BN254 build shipped, set as twenty times its slowest samples at the
// time (7.8 s, 11.9 s and 20.8 s, slower than BN254 measures now), rounded up to a
// minute. It was kept for BLS12-381, not lowered to the new samples. The factor is
// reasoned, not measured: a job can queue behind the two other relay paths of its
// process and behind the job it timed out on, a second relayer process can share the
// prover, and the production host may be slower than this one.
var defaultProofTimeouts = ProofTimeouts{
	ByBucket: map[int]time.Duration{
		4:  3 * time.Minute,
		8:  4 * time.Minute,
		16: 7 * time.Minute,
	},
	Other: DefaultProofTimeout,
}

// DefaultProofTimeouts is the budget table --proof-timeout starts from.
func DefaultProofTimeouts() ProofTimeouts { return defaultProofTimeouts.clone() }

func (t ProofTimeouts) clone() ProofTimeouts {
	return ProofTimeouts{ByBucket: maps.Clone(t.ByBucket), Other: t.Other}
}

// orDefaults fills what t leaves unset: the zero value is the default table, and a
// table without Other gets the default one.
func (t ProofTimeouts) orDefaults() ProofTimeouts {
	if len(t.ByBucket) == 0 && t.Other <= 0 {
		return DefaultProofTimeouts()
	}
	t = t.clone()
	if t.Other <= 0 {
		t.Other = defaultProofTimeouts.Other
	}
	return t
}

// For is the budget of a proof padded to bucket; 0 means the bucket is unknown.
func (t ProofTimeouts) For(bucket int) time.Duration {
	t = t.orDefaults()
	if d, ok := t.ByBucket[bucket]; ok && d > 0 {
		return d
	}
	return t.Other
}

// String writes t the way ParseProofTimeouts reads it, buckets ascending and Other
// last: "4=3m0s,8=4m0s,16=7m0s,15m0s".
func (t ProofTimeouts) String() string {
	t = t.orDefaults()
	parts := make([]string, 0, len(t.ByBucket)+1)
	for _, bucket := range slices.Sorted(maps.Keys(t.ByBucket)) {
		parts = append(parts, fmt.Sprintf("%d=%s", bucket, t.ByBucket[bucket]))
	}
	return strings.Join(append(parts, t.Other.String()), ",")
}

// ParseProofTimeouts reads a --proof-timeout value: comma-separated entries, each
// either N=duration (the budget of bucket N) or one bare duration (every bucket not
// listed).
//
//	16=8m        bucket 16 waits 8m, every other bucket keeps its default
//	30m          every bucket waits 30m
//	4=1m,30m     bucket 4 waits 1m, every other bucket 30m
//
// A bare duration replaces the whole default table, so "30m" means what it meant when
// the flag took a single duration. Every budget must be greater than 0, because
// waiting without a bound is the hang the flag exists to prevent, and N must be a
// bucket of the protocol's family (4, 8, ..., 128).
func ParseProofTimeouts(value string) (ProofTimeouts, error) {
	if strings.TrimSpace(value) == "" {
		return ProofTimeouts{}, fmt.Errorf("empty; give a duration (30m) or bucket=duration entries (16=8m)")
	}
	listed := map[int]time.Duration{}
	var other time.Duration
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		bucketText, durationText, perBucket := strings.Cut(entry, "=")
		if !perBucket {
			durationText = entry
		}
		d, err := time.ParseDuration(strings.TrimSpace(durationText))
		if err != nil {
			return ProofTimeouts{}, fmt.Errorf("%q: %w", entry, err)
		}
		if d <= 0 {
			return ProofTimeouts{}, fmt.Errorf("%q: must be greater than 0", entry)
		}
		if !perBucket {
			if other > 0 {
				return ProofTimeouts{}, fmt.Errorf("%q: only one duration without a bucket", entry)
			}
			other = d
			continue
		}
		bucket, err := strconv.Atoi(strings.TrimSpace(bucketText))
		if err != nil || !proverclient.IsPaddingBucket(bucket) {
			return ProofTimeouts{}, fmt.Errorf("%q: bucket must be one of %s", entry, bucketFamily())
		}
		if _, dup := listed[bucket]; dup {
			return ProofTimeouts{}, fmt.Errorf("%q: bucket %d given twice", entry, bucket)
		}
		listed[bucket] = d
	}
	if other > 0 {
		return ProofTimeouts{ByBucket: listed, Other: other}, nil
	}
	t := DefaultProofTimeouts()
	maps.Copy(t.ByBucket, listed)
	return t, nil
}

// bucketFamily lists the protocol's buckets for an error: "4, 8, 16, 32, 64, 128".
func bucketFamily() string {
	buckets := proverclient.PaddingBuckets()
	names := make([]string, len(buckets))
	for i, b := range buckets {
		names[i] = strconv.Itoa(b)
	}
	return strings.Join(names, ", ")
}
