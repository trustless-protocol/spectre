package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// #617 L-9: the lock directory under /tmp has a predictable name in a directory
// every local user can write. Another account that creates it first makes this
// user's relayer refuse to start until root removes it.

// lockPlaces points the shared and the private lock directory at temporary ones,
// with a fixed Cosmos signer address. An empty private path means the machine
// has no runtime directory for this user.
func lockPlaces(t *testing.T, shared, private string) {
	t.Helper()
	restoreDir, restorePrivate, restoreAddr := signerLockDir, signerLockPrivateDir, cosmosSignerAddressForLock
	signerLockDir = func() (string, error) { return shared, nil }
	signerLockPrivateDir = func() string { return private }
	cosmosSignerAddressForLock = func() (string, error) { return "cosmos1lockaddr", nil }
	t.Cleanup(func() {
		signerLockDir, signerLockPrivateDir, cosmosSignerAddressForLock = restoreDir, restorePrivate, restoreAddr
	})
}

// squattedDir is a lock directory another account got to first: here, one left
// open to every user.
func squattedDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "spectre-relayer-squatted")
	if err := os.Mkdir(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	return dir
}

// holdLockFile takes the flock on one lock file directly, as a process that
// locks only in that directory would.
func holdLockFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := openSignerLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("hold %q: %v", path, err)
	}
	t.Cleanup(func() {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	})
}

func TestSignerLockDirs(t *testing.T) {
	t.Run("without a runtime directory only the shared one is used", func(t *testing.T) {
		shared := filepath.Join(t.TempDir(), "shared")
		lockPlaces(t, shared, "")
		dirs, err := signerLockDirs()
		if err != nil || len(dirs) != 1 || dirs[0] != shared {
			t.Fatalf("dirs = %v, %v; want only %q", dirs, err, shared)
		}
	})

	t.Run("with a runtime directory the lock is taken in both", func(t *testing.T) {
		shared, private := filepath.Join(t.TempDir(), "shared"), filepath.Join(t.TempDir(), "private")
		lockPlaces(t, shared, private)
		dirs, err := signerLockDirs()
		if err != nil || len(dirs) != 2 || dirs[0] != private || dirs[1] != shared {
			t.Fatalf("dirs = %v, %v; want [%q %q]", dirs, err, private, shared)
		}
	})

	// The issue: the shared directory cannot be trusted. With a runtime
	// directory the process no longer has to refuse.
	t.Run("a squatted shared directory is left out when there is a runtime directory", func(t *testing.T) {
		private := filepath.Join(t.TempDir(), "private")
		lockPlaces(t, squattedDir(t), private)
		dirs, err := signerLockDirs()
		if err != nil || len(dirs) != 1 || dirs[0] != private {
			t.Fatalf("dirs = %v, %v; want only %q", dirs, err, private)
		}
	})

	t.Run("a squatted shared directory still refuses without a runtime directory", func(t *testing.T) {
		lockPlaces(t, squattedDir(t), "")
		if dirs, err := signerLockDirs(); err == nil {
			t.Fatalf("dirs = %v; a world-writable directory was accepted as the only lock directory", dirs)
		}
	})

	t.Run("both untrusted refuses", func(t *testing.T) {
		lockPlaces(t, squattedDir(t), squattedDir(t))
		if dirs, err := signerLockDirs(); err == nil {
			t.Fatalf("dirs = %v; two untrusted directories were accepted", dirs)
		}
	})
}

func TestSignerLocksWithARuntimeDirectory(t *testing.T) {
	const address = "cosmos1lockaddr"
	evmKey := []evmSignerLockKey{{chainID: "1"}}
	cosmosLockIn := func(dir string) string { return filepath.Join(dir, signerLockPrefix+address+".lock") }

	t.Run("a squatted shared directory no longer stops the process", func(t *testing.T) {
		private := filepath.Join(t.TempDir(), "private")
		lockPlaces(t, squattedDir(t), private)

		release, err := acquireCosmosSignerLock()
		if err != nil {
			t.Fatalf("Cosmos signer lock: %v", err)
		}
		defer release()
		releaseEVM, err := acquireEVMSignerLockKeys(evmKey)
		if err != nil {
			t.Fatalf("EVM signer lock: %v", err)
		}
		defer releaseEVM()

		// And the lock it took is real: a second process on the same key is refused.
		if second, err := acquireCosmosSignerLock(); err == nil {
			second()
			t.Fatal("a second process took the Cosmos signer lock held in the private directory")
		}
		if second, err := acquireEVMSignerLockKeys(evmKey); err == nil {
			second()
			t.Fatal("a second process took the EVM signer lock held in the private directory")
		}
	})

	// Two processes are held apart only by a lock they both take. A relayer that
	// locks only under /tmp -- an older build, or one started while the user had no
	// runtime directory -- must still stop this one.
	t.Run("a process that locks only in the shared directory is still seen", func(t *testing.T) {
		shared, private := filepath.Join(t.TempDir(), "shared"), filepath.Join(t.TempDir(), "private")
		lockPlaces(t, shared, private)
		holdLockFile(t, cosmosLockIn(shared))
		holdLockFile(t, evmSignerLockPathForDir(shared, evmKey[0]))

		release, err := acquireCosmosSignerLock()
		if err == nil {
			release()
			t.Fatal("the Cosmos signer lock was taken although the shared directory's lock is held")
		}
		if !strings.Contains(err.Error(), shared) {
			t.Fatalf("err = %v, want it to name the lock file in %q", err, shared)
		}
		// A refused acquire must not leave the private lock behind.
		holdLockFile(t, cosmosLockIn(private))

		if release, err := acquireEVMSignerLockKeys(evmKey); err == nil {
			release()
			t.Fatal("the EVM signer lock was taken although the shared directory's lock is held")
		}
		holdLockFile(t, evmSignerLockPathForDir(private, evmKey[0]))
	})

	// The other way round: a process that started while the shared directory was
	// squatted holds only the private lock.
	t.Run("a process that locks only in the private directory is still seen", func(t *testing.T) {
		shared, private := filepath.Join(t.TempDir(), "shared"), filepath.Join(t.TempDir(), "private")
		lockPlaces(t, shared, private)
		holdLockFile(t, cosmosLockIn(private))
		holdLockFile(t, evmSignerLockPathForDir(private, evmKey[0]))

		if release, err := acquireCosmosSignerLock(); err == nil {
			release()
			t.Fatal("the Cosmos signer lock was taken although the private directory's lock is held")
		}
		if release, err := acquireEVMSignerLockKeys(evmKey); err == nil {
			release()
			t.Fatal("the EVM signer lock was taken although the private directory's lock is held")
		}
	})

	t.Run("release frees both directories", func(t *testing.T) {
		shared, private := filepath.Join(t.TempDir(), "shared"), filepath.Join(t.TempDir(), "private")
		lockPlaces(t, shared, private)
		release, err := acquireCosmosSignerLock()
		if err != nil {
			t.Fatal(err)
		}
		release()
		holdLockFile(t, cosmosLockIn(shared))
		holdLockFile(t, cosmosLockIn(private))
	})
}

func TestSignerLockPrivateDirUnder(t *testing.T) {
	uid := os.Getuid()
	if uid < 0 {
		t.Skip("uid-based path is not used on this platform")
	}
	runtimeOf := func(root string) string { return filepath.Join(root, strconv.Itoa(uid)) }

	t.Run("a runtime directory of this user is used", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(runtimeOf(root), 0o700); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(runtimeOf(root), signerLockDirName)
		if got := signerLockPrivateDirUnder(root, uid); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		// Finding it creates nothing: the lock directory is made when a lock is taken.
		if _, err := os.Lstat(want); !os.IsNotExist(err) {
			t.Fatalf("resolving the path created %q (%v)", want, err)
		}
	})

	t.Run("no runtime directory", func(t *testing.T) {
		if got := signerLockPrivateDirUnder(t.TempDir(), uid); got != "" {
			t.Fatalf("got %q, want none: the runtime directory is never created here", got)
		}
	})

	t.Run("a runtime directory open to others is not used", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(runtimeOf(root), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(runtimeOf(root), 0o777); err != nil {
			t.Fatal(err)
		}
		if got := signerLockPrivateDirUnder(root, uid); got != "" {
			t.Fatalf("got %q, want none", got)
		}
	})

	t.Run("a symlink in its place is not used", func(t *testing.T) {
		root, elsewhere := t.TempDir(), t.TempDir()
		if err := os.Symlink(elsewhere, runtimeOf(root)); err != nil {
			t.Fatal(err)
		}
		if got := signerLockPrivateDirUnder(root, uid); got != "" {
			t.Fatalf("got %q, want none", got)
		}
	})

	t.Run("another user's runtime directory is not used", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(runtimeOf(root), 0o700); err != nil {
			t.Fatal(err)
		}
		restore := signerLockOwner
		signerLockOwner = func() int { return uid + 1 } // the directory is ours; pretend we are someone else
		t.Cleanup(func() { signerLockOwner = restore })
		if got := signerLockPrivateDirUnder(root, uid); got != "" {
			t.Fatalf("got %q, want none", got)
		}
	})
}

// The private directory is under a literal path for the reason the shared one
// is: an environment variable must not decide where the lock goes, or two
// processes with different environments take different locks and both start.
func TestSignerLockPrivateDir_IgnoresTheEnvironment(t *testing.T) {
	baseline := realSignerLockPrivateDir()
	for _, envVar := range []string{"HOME", "XDG_CACHE_HOME", "TMPDIR", "XDG_RUNTIME_DIR"} {
		t.Setenv(envVar, t.TempDir())
	}
	if got := realSignerLockPrivateDir(); got != baseline {
		t.Fatalf("the private lock directory moved with the environment: %q then %q", baseline, got)
	}
	if baseline != "" && !strings.HasPrefix(baseline, signerLockRuntimeRoot+"/") {
		t.Fatalf("private lock directory %q is not under %s", baseline, signerLockRuntimeRoot)
	}
}
