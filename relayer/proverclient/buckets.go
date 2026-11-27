package proverclient

import "slices"

// IsPaddingBucket reports whether n is a bucket of the protocol's family
// (paddingBuckets, spectre-prover's witness.SupportedBuckets), whether or not a given
// prover serves it.
func IsPaddingBucket(n int) bool { return slices.Contains(paddingBuckets, n) }

// PaddingBuckets is the protocol's bucket family, ascending: a copy of paddingBuckets.
func PaddingBuckets() []int { return slices.Clone(paddingBuckets) }
