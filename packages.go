// Package ci is documented in doc.go.
// cspell:ignore dpkg noninteractive
package ci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// defaultDpkgStatusFile is the path to the dpkg status database used when
// EnsurePackagesOptions.DpkgStatusFile is empty.
const defaultDpkgStatusFile = "/var/lib/dpkg/status"

// DefaultAptLockPath is used when EnsurePackagesOptions.LockPath is empty and
// the CI_APT_LOCK_PATH env variable is not set.
const DefaultAptLockPath = "/var/lock/go-lib-ci-apt.lock"

// AptLockPathEnv overrides DefaultAptLockPath at run time.
const AptLockPathEnv = "CI_APT_LOCK_PATH"

// lockPollInterval is the pause between attempts to take a busy apt lock.
const lockPollInterval = 100 * time.Millisecond

// EnsurePackagesOptions controls EnsurePackages behavior.
type EnsurePackagesOptions struct {
	// DpkgStatusFile overrides the path to the dpkg status database.
	// When empty, /var/lib/dpkg/status is used.
	DpkgStatusFile string
	// LockPath is the advisory lock file shared by concurrent callers,
	// AptLockPathEnv or DefaultAptLockPath when empty. It must be a regular
	// file. A new or own empty file gets mode 0666, and an existing one is
	// opened read-only.
	LockPath string
	// Stdout receives the apt-get stdout. Defaults to os.Stdout.
	Stdout io.Writer
	// Stderr receives the apt-get stderr and progress lines. Defaults to
	// os.Stderr.
	Stderr io.Writer
	// SudoBinary overrides the sudo binary. Defaults to "sudo".
	SudoBinary string
	// AptGetBinary overrides the apt-get binary. Defaults to "apt-get".
	AptGetBinary string
}

// EnsurePackages installs the missing Debian packages via `sudo apt-get` under
// a file lock at LockPath, reading the dpkg status again once the lock is held.
// Names must match [a-z0-9][a-z0-9+.-]* without a trailing "-".
//
// Canceling ctx ends the wait for the lock, and a package in status
// "hold ok installed" counts as installed.
func EnsurePackages(ctx context.Context, packages []string,
	opts EnsurePackagesOptions) error {
	if len(packages) == 0 {
		return nil
	}
	names, err := packageNames(packages)
	if err != nil {
		return err
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	statusFile := opts.DpkgStatusFile
	if statusFile == "" {
		statusFile = defaultDpkgStatusFile
	}
	installed, err := readInstalledPackages(statusFile)
	if err != nil {
		return fmt.Errorf("read dpkg status: %w", err)
	}
	var missing []string
	for _, pkg := range names {
		fmt.Fprintf(stdout, "==> package [%s]… ", pkg)
		if installed[pkg] {
			fmt.Fprintln(stdout, "exist")
			continue
		}
		fmt.Fprintln(stdout, "install")
		missing = append(missing, pkg)
	}
	if len(missing) == 0 {
		return nil
	}
	lockPath := opts.LockPath
	if lockPath == "" {
		lockPath = os.Getenv(AptLockPathEnv)
	}
	if lockPath == "" {
		lockPath = DefaultAptLockPath
	}
	unlock, err := acquireFileLock(ctx, lockPath)
	if err != nil {
		return fmt.Errorf("acquire apt lock %s: %w", lockPath, err)
	}
	defer unlock()
	// The previous lock holder may have installed or removed packages while
	// this caller waited, so the whole list is checked again.
	installed, err = readInstalledPackages(statusFile)
	if err != nil {
		return fmt.Errorf("read dpkg status: %w", err)
	}
	missing = slices.DeleteFunc(names, func(pkg string) bool { return installed[pkg] })
	if len(missing) == 0 {
		return nil
	}
	sudo := opts.SudoBinary
	if sudo == "" {
		sudo = "sudo"
	}
	apt := opts.AptGetBinary
	if apt == "" {
		apt = "apt-get"
	}
	if err := runAptGet(ctx, sudo, apt, stdout, stderr, "update"); err != nil {
		return fmt.Errorf("apt-get update: %w", err)
	}
	args := append([]string{"install", "--no-install-recommends", "-y", "--"}, missing...)
	if err := runAptGet(ctx, sudo, apt, stdout, stderr, args...); err != nil {
		return fmt.Errorf("apt-get install: %w", err)
	}
	return nil
}

// packageNames checks the whole list before anything is read and drops
// duplicates. apt-get takes name:arch, name=version and name/release as
// selectors that never match a dpkg Package field, and a trailing "-" as removal.
func packageNames(packages []string) ([]string, error) {
	seen := make(map[string]struct{}, len(packages))
	names := make([]string, 0, len(packages))
	for _, pkg := range packages {
		if pkg == "" {
			return nil, fmt.Errorf("empty package name provided")
		}
		if !validPackageName(pkg) {
			return nil, fmt.Errorf("bad package name %q", pkg)
		}
		if _, ok := seen[pkg]; ok {
			continue
		}
		seen[pkg] = struct{}{}
		names = append(names, pkg)
	}
	return names, nil
}

func validPackageName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case i > 0 && (c == '+' || c == '.' || c == '-'):
		default:
			return false
		}
	}
	return !strings.HasSuffix(name, "-")
}

func runAptGet(
	ctx context.Context, sudo, apt string, stdout, stderr io.Writer, args ...string,
) error {
	cmd := exec.CommandContext(ctx, sudo, append([]string{apt}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	kill := killFn // snapshot before goroutine to avoid races with test hooks
	cmd.Cancel = func() error {
		if err := kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if err == syscall.ESRCH {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	environ := os.Environ()
	env := make([]string, 0, len(environ)+1)
	for _, e := range environ {
		if !strings.HasPrefix(e, "DEBIAN_FRONTEND=") {
			env = append(env, e)
		}
	}
	env = append(env, "DEBIAN_FRONTEND=noninteractive")
	cmd.Env = env
	return cmd.Run()
}

// readInstalledPackages returns the set of packages whose Status in the dpkg
// status file is "install ok installed" or "hold ok installed". The file is
// read whole: a line limit lets one long field break every lookup.
func readInstalledPackages(path string) (map[string]bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	installed := make(map[string]bool)
	var name, status string
	flush := func() {
		if name != "" && installedStatus(status) {
			installed[name] = true
		}
		name, status = "", ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		// A line starting with a space or a tab continues the previous field.
		if line[0] == ' ' || line[0] == '\t' {
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		field = strings.TrimSpace(field)
		if strings.EqualFold(field, "Package") {
			name = strings.TrimSpace(value)
		} else if strings.EqualFold(field, "Status") {
			status = value
		}
	}
	flush()
	return installed, nil
}

func installedStatus(status string) bool {
	words := strings.Fields(status)
	return len(words) == 3 && (words[0] == "install" || words[0] == "hold") &&
		words[1] == "ok" && words[2] == "installed"
}

var (
	// flockFn is called to acquire/release the kernel advisory lock. Overridden
	// in tests to simulate flock errors without touching the real syscall.
	flockFn = unix.Flock
	// fstatFn, lstatFn, statFn and fchmodFn are overridden in tests to
	// simulate metadata failures and a replaced lock path.
	fstatFn  = unix.Fstat
	lstatFn  = unix.Lstat
	statFn   = unix.Stat
	fchmodFn = unix.Fchmod
	// killFn sends a signal to a process group. Overridden in tests to simulate
	// ESRCH without spawning a real process.
	killFn = syscall.Kill
)

// acquireFileLock polls a non-blocking flock, so cancellation ends the wait
// at once and nothing outlives the call. Separate opens of one file conflict
// even inside one process, so no in-process mutex is needed.
func acquireFileLock(ctx context.Context, path string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	fd := int(f.Fd())
	flock := flockFn // snapshot so the unlock below uses the same hook
	for {
		err := flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		// The shared wait of Retry: tests that stub it see the polls too.
		if err := retryWait(ctx, lockPollInterval); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = flock(fd, unix.LOCK_UN)
			_ = f.Close()
		})
	}, nil
}

// openLockFile opens the lock file so that every user sharing it can lock it:
// flock needs only a read-only descriptor. O_NONBLOCK keeps a FIFO planted at
// the path from hanging the open.
func openLockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path,
		os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NONBLOCK, 0o666)
	if errors.Is(err, fs.ErrExist) {
		f, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}
	if err != nil {
		return nil, err
	}
	if err := checkLockFile(f, path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// checkLockFile accepts only a regular file that path still names. The umask
// trims the mode of a new file, so an own empty file gets 0666 back, but never
// through a symlink, whose target may be anything.
func checkLockFile(f *os.File, path string) error {
	var opened unix.Stat_t
	if err := fstatFn(int(f.Fd()), &opened); err != nil {
		return err
	}
	if opened.Mode&unix.S_IFMT != unix.S_IFREG {
		return errors.New("not a regular file")
	}
	if opened.Mode&0o777 != 0o666 && opened.Size == 0 &&
		int(opened.Uid) == os.Geteuid() {
		var link unix.Stat_t
		if err := lstatFn(path, &link); err != nil {
			return err
		}
		if link.Mode&unix.S_IFMT == unix.S_IFREG && link.Dev == opened.Dev &&
			link.Ino == opened.Ino {
			if err := fchmodFn(int(f.Fd()), 0o666); err != nil {
				return err
			}
		}
	}
	var named unix.Stat_t
	if err := statFn(path, &named); err != nil {
		return err
	}
	if named.Dev != opened.Dev || named.Ino != opened.Ino {
		return errors.New("the lock path was replaced")
	}
	return nil
}
