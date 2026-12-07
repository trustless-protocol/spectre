package main

import (
	"os"
	"testing"
)

// realSignerLockPrivateDir is the production resolver, kept for the tests that
// are about which inputs it reads.
var realSignerLockPrivateDir = signerLockPrivateDir

// TestMain turns the per-user runtime directory off for the whole package. Lock
// tests stand in for the shared directory with a temporary one; left on, every
// one of them would also take real locks under /run/user on a machine that has a
// runtime directory for this user. The tests about that directory set their own.
func TestMain(m *testing.M) {
	signerLockPrivateDir = func() string { return "" }
	os.Exit(m.Run())
}
