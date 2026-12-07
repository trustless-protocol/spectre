package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// signerLockDirName identifies the shared per-user lock directory. It must not
// be derived from a relay's state or working directory: those are deliberately
// per-path values, so a lock located under either would let two processes take
// different files.
const signerLockDirName = "spectre-relayer"

// signerLockRoot is a literal on purpose: every stdlib helper that would name a
// directory for us reads an environment variable (TMPDIR for os.TempDir,
// XDG_CACHE_HOME/HOME for os.UserCacheDir), and an environment variable is
// exactly what must not decide this path.
const signerLockRoot = "/tmp"

// signerLockDir resolves the one directory every relay process of this user, on
// this machine, agrees on. It is a seam for lock tests, which must not write
// outside their temporary directory.
//
// It reads no environment variable. --env-file is applied before the lock is taken;
// using os.UserCacheDir here would let processes with different HOME or
// XDG_CACHE_HOME values acquire different files and both start.
var signerLockDir = func() (string, error) {
	uid := os.Getuid()
	if uid < 0 {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("signer lock: no directory to place it in: %w", err)
		}
		return filepath.Join(cache, signerLockDirName), nil
	}
	return filepath.Join(signerLockRoot, fmt.Sprintf("%s-%d", signerLockDirName, uid)), nil
}

// signerLockRuntimeRoot is where logind keeps each user's runtime directory,
// /run/user/<uid>: created by root, owned by the user, mode 0700. It is a
// literal for the same reason as signerLockRoot. XDG_RUNTIME_DIR names the same
// place, and an environment variable must not decide where the lock goes.
const signerLockRuntimeRoot = "/run/user"

// signerLockPrivateDir is this user's lock directory under their runtime
// directory, or "" when the machine has no runtime directory for them. It is a
// seam for lock tests, which must not take locks outside their temporary
// directory.
var signerLockPrivateDir = func() string {
	return signerLockPrivateDirUnder(signerLockRuntimeRoot, os.Getuid())
}

// signerLockPrivateDirUnder is signerLockPrivateDir for a given runtime root. The
// user's runtime directory is used only as found: it is never created here, and
// one that is missing, a symlink, another user's, or writable by others counts as
// absent.
func signerLockPrivateDirUnder(runtimeRoot string, uid int) string {
	if uid < 0 {
		return ""
	}
	runtime := filepath.Join(runtimeRoot, strconv.Itoa(uid))
	if err := checkSignerLockDir(runtime); err != nil {
		return ""
	}
	return filepath.Join(runtime, signerLockDirName)
}

// signerLockDirs returns every directory a signer lock is taken in, each created
// and checked. A process holds its lock in all of them.
//
// The shared directory under /tmp has a predictable name in a directory every
// local user can write, so another account can create it first and this user's
// relayer then refuses to start until root removes it (#617 L-9). No other
// account can create anything under the user's runtime directory, so when the
// machine has one the lock is taken there as well, and a shared directory that
// cannot be trusted no longer stops the process.
//
// Both, not the private one instead: two processes are held apart only by a lock
// they both take. A relayer that locks only under /tmp -- an older build, or one
// started while the user had no runtime directory -- must still collide with this
// one, and it does as long as the shared directory is usable.
func signerLockDirs() ([]string, error) {
	shared, err := signerLockDir()
	if err != nil {
		return nil, err
	}
	private := signerLockPrivateDir()
	if private == "" {
		if err := ensureSignerLockDir(shared); err != nil {
			return nil, err
		}
		return []string{shared}, nil
	}

	var dirs []string
	privateErr := ensureSignerLockDir(private)
	if privateErr == nil {
		dirs = append(dirs, private)
	}
	sharedErr := ensureSignerLockDir(shared)
	if sharedErr == nil {
		dirs = append(dirs, shared)
	}
	switch {
	case len(dirs) == 0:
		return nil, errors.Join(sharedErr, privateErr)
	case sharedErr != nil:
		log.Printf("WARN %v. Taking the signer lock in %q only, which no other account can create. "+
			"A relayer that locks only under %s (an older build, or one started without a runtime directory) "+
			"is not held off by it", sharedErr, private, signerLockRoot)
	case privateErr != nil:
		log.Printf("WARN %v. Taking the signer lock in %q only", privateErr, shared)
	}
	return dirs, nil
}

// signerLockOwner is the uid the lock directory must belong to. A seam only so a
// test can stand in for a directory another user owns.
var signerLockOwner = os.Getuid

// ensureSignerLockDir creates the lock directory if it is missing and refuses
// one this user cannot trust.
//
// The directory sits in /tmp, which every local user can write. Trusted as found,
// another user could create it first: owned by them it makes start fail with a
// bare permission error; world-writable, or a symlink to a directory they
// control, it lets them remove a held lock file so two relayers on one key both
// start (#575 L6). It must be a real directory, owned by this user, that no one
// else can write.
func ensureSignerLockDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("signer lock: create %q: %w", dir, err)
	}
	return checkSignerLockDir(dir)
}

// checkSignerLockDir is the trust check of ensureSignerLockDir without the
// create: dir must already be a real directory, owned by this user, that no one
// else can write.
func checkSignerLockDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("signer lock: inspect %q: %w", dir, err)
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("signer lock: %q is a symlink; refusing to place locks where it points. Remove it", dir)
	case !info.IsDir():
		return fmt.Errorf("signer lock: %q is not a directory. Remove it", dir)
	case info.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("signer lock: %q has mode %04o; other users can write it and replace a held lock. "+
			"Run chmod 700 on it, or remove it", dir, info.Mode().Perm())
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		if owner, want := int(stat.Uid), signerLockOwner(); owner != want {
			return fmt.Errorf("signer lock: %q is owned by uid %d, not this user (uid %d); "+
				"another account created it. Remove it as that user or root", dir, owner, want)
		}
	}
	return nil
}

// openSignerLockFile opens (creating) one lock file without following a symlink
// in its place.
func openSignerLockFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%q is a symlink; refusing to lock through it: %w", path, err)
	}
	return file, err
}
