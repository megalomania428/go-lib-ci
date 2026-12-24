// Package ci is documented in doc.go.
package ci

// cspell:ignore oneline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type gitConfig struct {
	binary, dir, url, ref, filter, base, head, match string
	depth, maxCount                                  int
	bare, mergeBase                                  bool
	paths                                            []string
	stdout, stderr                                   io.Writer
}

// GitOption configures the Git helpers.
type GitOption func(*gitConfig)

// WithGitBinary overrides the git executable.
func WithGitBinary(path string) GitOption {
	return func(c *gitConfig) { c.binary = path }
}

// WithGitDir sets the clone destination or working tree, defaulting to ".". GIT_DIR
// and GIT_WORK_TREE inherited from the environment still override the repository and
// the working tree that git finds from it.
func WithGitDir(dir string) GitOption { return func(c *gitConfig) { c.dir = dir } }

// WithGitStderr sets the error stream.
func WithGitStderr(w io.Writer) GitOption {
	return func(c *gitConfig) { c.stderr = w }
}

// withGitStdout sets the output stream of GitClone, defaulting to os.Stdout.
func withGitStdout(w io.Writer) GitOption {
	return func(c *gitConfig) { c.stdout = w }
}

// WithGitURL sets the clone URL.
func WithGitURL(url string) GitOption { return func(c *gitConfig) { c.url = url } }

// WithGitRef sets the tag or branch.
func WithGitRef(ref string) GitOption { return func(c *gitConfig) { c.ref = ref } }

// WithGitDepth sets clone depth; zero keeps full history.
func WithGitDepth(n int) GitOption { return func(c *gitConfig) { c.depth = n } }

// WithGitBare requests a bare clone.
func WithGitBare(bare bool) GitOption { return func(c *gitConfig) { c.bare = bare } }

// WithGitFilter sets a partial-clone filter such as blob:none.
func WithGitFilter(spec string) GitOption {
	return func(c *gitConfig) { c.filter = spec }
}

// WithGitBase sets the comparison base.
func WithGitBase(ref string) GitOption { return func(c *gitConfig) { c.base = ref } }

// WithGitHead sets the comparison head, defaulting to HEAD.
func WithGitHead(ref string) GitOption { return func(c *gitConfig) { c.head = ref } }

// WithGitMergeBase uses a triple-dot comparison in GitChangedFiles.
func WithGitMergeBase(on bool) GitOption {
	return func(c *gitConfig) { c.mergeBase = on }
}

// WithGitPaths restricts diff, log or show to paths.
func WithGitPaths(paths ...string) GitOption {
	return func(c *gitConfig) { c.paths = paths }
}

// WithGitMatch sets the previous-tag pattern.
func WithGitMatch(pattern string) GitOption {
	return func(c *gitConfig) { c.match = pattern }
}

// WithGitMaxCount limits log entries.
func WithGitMaxCount(n int) GitOption {
	return func(c *gitConfig) { c.maxCount = n }
}
func newGitConfig(opts []GitOption) *gitConfig {
	c := &gitConfig{binary: "git", dir: ".", head: "HEAD", stderr: os.Stderr}
	for _, opt := range opts {
		opt(c)
	}
	return c
}
func (c *gitConfig) output(ctx context.Context, args ...string) (string, error) {
	return c.outputEnv(ctx, nil, args...)
}
func (c *gitConfig) outputEnv(ctx context.Context, env []string,
	args ...string) (string, error) {
	return CommandOutput(ctx, WithCommand(c.binary, args...), WithCommandDir(c.dir),
		WithCommandStderr(c.stderr), WithCommandEnv(env...))
}

// GitClone clones URL at Ref into Dir, with optional depth, bare mode and filter.
func GitClone(ctx context.Context, opts ...GitOption) error {
	c := newGitConfig(opts)
	if c.url == "" {
		return fmt.Errorf("GitClone: URL: %w", ErrMissingOption)
	}
	if c.ref == "" {
		return fmt.Errorf("GitClone: ref: %w", ErrMissingOption)
	}
	args := []string{"clone", "--branch", c.ref}
	if c.depth > 0 {
		args = append(args, "--depth", strconv.Itoa(c.depth))
	}
	if c.bare {
		args = append(args, "--bare")
	}
	if c.filter != "" {
		args = append(args, "--filter="+c.filter)
	}
	args = append(args, "--", c.url, c.dir)
	return RunCommand(ctx, WithCommand(c.binary, args...), WithCommandStdout(c.stdout),
		WithCommandStderr(c.stderr))
}

// GitChangedFiles returns paths changed between Base and Head, relative to the
// repository root even when diff.relative is set in Git configuration. It needs Git
// 2.28 or newer for --no-relative.
func GitChangedFiles(ctx context.Context, opts ...GitOption) ([]string, error) {
	c := newGitConfig(opts)
	if c.base == "" {
		return nil, fmt.Errorf("GitChangedFiles: base: %w", ErrMissingOption)
	}
	sep := ".."
	if c.mergeBase {
		sep = "..."
	}
	out, err := c.output(ctx, "diff", "--name-only", "--no-relative", "--no-renames", "-z",
		"--end-of-options", c.base+sep+c.head, "--")
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), nil
}

// GitPreviousTag finds the nearest matching tag reachable from Ref, excluding Ref.
//
// It returns an empty string without an error only when git exits with code 128 and
// a diagnostic line starts with "fatal: No names found" or "fatal: No tags can
// describe"; any other failure is an error.
//
// Glob characters in the excluded tag name are escaped, so only that exact tag is
// excluded.
func GitPreviousTag(ctx context.Context, opts ...GitOption) (string, error) {
	c := newGitConfig(opts)
	if c.ref == "" {
		return "", fmt.Errorf("GitPreviousTag: ref: %w", ErrMissingOption)
	}
	if c.match == "" {
		return "", fmt.Errorf("GitPreviousTag: match: %w", ErrMissingOption)
	}
	var diagnostic bytes.Buffer
	c.stderr = &diagnostic
	exclude := escapeGlob(strings.TrimPrefix(c.ref, "refs/tags/"))
	out, err := c.outputEnv(ctx, []string{"LC_ALL=C"}, "describe", "--tags",
		"--abbrev=0", "--match", c.match, "--exclude", exclude, "--end-of-options", c.ref)
	if err == nil {
		return strings.TrimSpace(out), nil
	}
	if noTagFound(err, diagnostic.String()) {
		return "", nil
	}
	return "", fmt.Errorf("describe %s: %s: %w", c.ref, diagnostic.String(), err)
}

// noTagFound tells a missing tag from other failures: git exits with code 128 on
// every fatal error, so only these diagnostics at a line start mean "no tag".
func noTagFound(err error, diagnostic string) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 128 {
		return false
	}
	for _, line := range strings.Split(strings.TrimSpace(diagnostic), "\n") {
		if strings.HasPrefix(line, "fatal: No names found") ||
			strings.HasPrefix(line, "fatal: No tags can describe") {
			return true
		}
	}
	return false
}

// escapeGlob makes git's glob matching treat every character of name literally. It works
// on bytes, so ref names that are not valid UTF-8 pass through unchanged.
func escapeGlob(name string) string {
	var b strings.Builder
	for i := range len(name) {
		if strings.IndexByte(`*?[\`, name[i]) >= 0 {
			b.WriteByte('\\')
		}
		b.WriteByte(name[i])
	}
	return b.String()
}

// GitDiff returns a path-restricted diff between Base and Head without color or an
// external diff driver from Git configuration.
func GitDiff(ctx context.Context, opts ...GitOption) (string, error) {
	c := newGitConfig(opts)
	if c.base == "" {
		return "", fmt.Errorf("GitDiff: base: %w", ErrMissingOption)
	}
	args := append([]string{"diff", "--no-color", "--no-ext-diff", "--end-of-options",
		c.base, c.head, "--"}, c.paths...)
	return c.output(ctx, args...)
}

// GitLog returns a path-restricted, one-line log without merge commits, color or
// ref decorations from Git configuration.
func GitLog(ctx context.Context, opts ...GitOption) (string, error) {
	c := newGitConfig(opts)
	if c.base == "" {
		return "", fmt.Errorf("GitLog: base: %w", ErrMissingOption)
	}
	args := []string{"log", "--no-color", "--no-decorate", "--oneline", "--no-merges"}
	if c.maxCount > 0 {
		args = append(args, "-n", strconv.Itoa(c.maxCount))
	}
	args = append(args, "--end-of-options", c.base+".."+c.head, "--")
	return c.output(ctx, append(args, c.paths...)...)
}

// GitShow returns Paths[0] at Ref without color or an external diff driver from Git
// configuration.
func GitShow(ctx context.Context, opts ...GitOption) (string, error) {
	c := newGitConfig(opts)
	if c.ref == "" {
		return "", fmt.Errorf("GitShow: ref: %w", ErrMissingOption)
	}
	if len(c.paths) == 0 {
		return "", fmt.Errorf("GitShow: path: %w", ErrMissingOption)
	}
	return c.output(ctx, "show", "--no-color", "--no-ext-diff", "--end-of-options",
		c.ref+":"+c.paths[0])
}
