// Package ci is documented in doc.go.
package ci

// cspell:ignore LZMA lzma

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type archiveConfig struct {
	source, output, part, binary string
	stdout, stderr               io.Writer
}

// ArchiveOption configures ArchiveTarXz and Archive7z.
type ArchiveOption func(*archiveConfig)

// WithArchiveSource sets the required file or directory to pack.
func WithArchiveSource(path string) ArchiveOption {
	return func(c *archiveConfig) { c.source = path }
}

// WithArchiveOutput sets the required archive destination.
func WithArchiveOutput(path string) ArchiveOption {
	return func(c *archiveConfig) { c.output = path }
}

// WithArchiveBinary overrides tar or 7z.
func WithArchiveBinary(path string) ArchiveOption {
	return func(c *archiveConfig) { c.binary = path }
}

// WithArchiveStdout sets command stdout. ArchiveTarXz ignores it, because tar writes
// the archive to stdout.
func WithArchiveStdout(w io.Writer) ArchiveOption {
	return func(c *archiveConfig) { c.stdout = w }
}

// WithArchiveStderr sets command stderr.
func WithArchiveStderr(w io.Writer) ArchiveOption {
	return func(c *archiveConfig) { c.stderr = w }
}
func newArchiveConfig(binary string, opts []ArchiveOption) (*archiveConfig, error) {
	c := &archiveConfig{binary: binary, stdout: os.Stdout, stderr: os.Stderr}
	for _, opt := range opts {
		opt(c)
	}
	if c.source == "" {
		return nil, fmt.Errorf("archive: source: %w", ErrMissingOption)
	}
	if c.output == "" {
		return nil, fmt.Errorf("archive: output: %w", ErrMissingOption)
	}
	var err error
	c.source, err = filepath.Abs(c.source)
	if err != nil {
		return nil, fmt.Errorf("resolve source: %w", err)
	}
	c.output, err = filepath.Abs(c.output)
	if err != nil {
		return nil, fmt.Errorf("resolve output: %w", err)
	}
	if filepath.Dir(c.source) == c.source {
		return nil, fmt.Errorf("archive: source %s has no base name", c.source)
	}
	// p7zip reads an @name argument as a list file even after "--".
	if binary == "7z" && strings.HasPrefix(filepath.Base(c.source), "@") {
		return nil, fmt.Errorf("archive: 7z reads source %s as a list file", c.source)
	}
	if filepath.Dir(c.output) == c.output {
		return nil, fmt.Errorf("archive: output %s has no file name", c.output)
	}
	sourceInfo, err := os.Lstat(c.source)
	if err != nil {
		return nil, fmt.Errorf("inspect source: %w", err)
	}
	if info, err := os.Lstat(c.output); err == nil && info.IsDir() {
		return nil, fmt.Errorf("archive: output %s is a directory", c.output)
	}
	c.part = filepath.Join(filepath.Dir(c.output), "."+filepath.Base(c.output)+".part")
	if resolveSymlinks(c.output) == resolveSymlinks(c.part) {
		return nil, fmt.Errorf("archive: output %s links to the partial file", c.output)
	}
	realSource := resolveSymlinks(c.source)
	sourceEntry := filepath.Join(resolveSymlinks(filepath.Dir(c.source)),
		filepath.Base(c.source))
	prefix := strings.TrimSuffix(realSource, string(os.PathSeparator)) +
		string(os.PathSeparator)
	for _, path := range []string{c.output, resolveSymlinks(c.output), c.part} {
		dest := filepath.Join(resolveSymlinks(filepath.Dir(path)), filepath.Base(path))
		// SameFile catches aliases that paths miss: hard links, bind mounts and names
		// differing only in case on a case-insensitive file system.
		info, statErr := os.Lstat(path)
		if dest == realSource || dest == sourceEntry || strings.HasPrefix(dest, prefix) ||
			statErr == nil && os.SameFile(info, sourceInfo) {
			return nil, fmt.Errorf("archive: %s is the source or lies inside it", path)
		}
	}
	return c, nil
}

// resolveSymlinks resolves the longest existing prefix of an absolute path and keeps
// the missing rest as given. The root always resolves, so the loop ends.
func resolveSymlinks(path string) string {
	rest := ""
	for {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(resolved, rest)
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = filepath.Dir(path)
	}
}

// closePartial closes the partial archive the call created. Tests override it,
// because a network file system may report a failed write only on close.
var closePartial = (*os.File).Close

// write runs the packer into the partial file and renames it over the output only
// after success, so a failed or canceled run keeps the previous archive.
//
// With toStdout the call creates the partial file and passes it as the packer's
// stdout, so a packer child left after cancellation never creates it by name. A
// failed close before the rename is a failure.
func (c *archiveConfig) write(
	ctx context.Context,
	toStdout bool,
	opts ...CommandOption,
) error {
	if err := os.Remove(c.part); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale partial archive: %w", err)
	}
	stdout := c.stdout
	var file *os.File
	if toStdout {
		var err error
		// Mode 0o666 leaves the permissions to the umask, as when tar created the file.
		file, err = os.OpenFile(c.part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if err != nil {
			return fmt.Errorf("create partial archive: %w", err)
		}
		defer func() { _ = file.Close() }()
		stdout = file
	}
	opts = append(opts, WithCommandStdout(stdout), WithCommandStderr(c.stderr))
	if err := RunCommand(ctx, opts...); err != nil {
		_ = os.Remove(c.part)
		return err
	}
	if file != nil {
		if err := closePartial(file); err != nil {
			_ = os.Remove(c.part)
			return fmt.Errorf("close partial archive: %w", err)
		}
	}
	if err := os.Rename(c.part, c.output); err != nil {
		_ = os.Remove(c.part)
		return fmt.Errorf("replace archive: %w", err)
	}
	return nil
}

// ArchiveTarXz packs Source by base name with tar and xz -T0 -9e. A context canceled
// before the call returns its error before any check.
//
// Source must exist and have a base name. Output must not be a directory, Source,
// another name of the same file, a path inside Source or a link to an existing
// partial file. These checks run before anything on disk changes.
//
// The call creates ".<name>.part" next to Output, and tar writes the archive into
// it through stdout. On success the file replaces Output; a failure or cancellation
// removes it and keeps the previous archive.
//
// Calls with the same Output share the partial file and must not run concurrently.
//
// A canceled run stops tar, but the xz child may finish in the background on the
// removed partial file. When Stderr is a writer other than an *os.File, the call
// returns only after it exits; nil means os.Stderr.
func ArchiveTarXz(ctx context.Context, opts ...ArchiveOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, err := newArchiveConfig("tar", opts)
	if err != nil {
		return err
	}
	return c.write(ctx, true, WithCommand(c.binary, "-C", filepath.Dir(c.source),
		"--use-compress-program=xz -T0 -9e", "-cf", "-", "--", filepath.Base(c.source)))
}

// Archive7z packs Source by base name with 7z and maximum LZMA2 compression. It
// handles cancellation, checks paths and replaces Output through the same partial
// file as ArchiveTarXz, but 7z creates that file by name itself.
//
// Calls with the same Output share the partial file and must not run concurrently.
//
// Archive7z keeps Output exactly as given without an added ".7z" and rejects a
// Source name starting with "@". The -spd switch keeps wildcard characters in the
// name literal.
//
// A relative Binary with a directory is resolved against the current directory,
// not against Source's.
func Archive7z(ctx context.Context, opts ...ArchiveOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, err := newArchiveConfig("7z", opts)
	if err != nil {
		return err
	}
	binary := c.binary
	// Joining without Clean keeps "link/../7z" resolved by the kernel, as typed.
	if strings.ContainsRune(binary, os.PathSeparator) && !filepath.IsAbs(binary) {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("resolve program: %w", err)
		}
		binary = wd + string(os.PathSeparator) + binary
	}
	return c.write(ctx, false, WithCommand(binary, "a", "-t7z", "-m0=lzma2", "-mx=9",
		"-spd", c.part, "--", filepath.Base(c.source)),
		WithCommandDir(filepath.Dir(c.source)))
}
