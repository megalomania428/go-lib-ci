// Package ci provides reusable helpers for CI/CD Go programs: apt package
// installation with an inter-process lock, downloads of URLs and GitHub release
// assets, Vault KV v2 secrets and molecule test setup.
//
// Downloads retry, verify sha256, show a curl-like progress bar and stop on a
// low-speed watchdog. Both public and private repositories are supported.
//
// The network helpers – downloads, GitHub releases, Telegram and Vault – retry
// through Retry and by default use a client built on NewHTTPClient, which drops
// credential headers after a redirect to another origin.
//
// Retry waits by the BackoffOptions schedule within MaxRetriesTime and adds a
// pause asked by the server to the backoff. Success and a permanent failure
// return as they are, even with ctx canceled.
//
// Otherwise a canceled Retry returns the context error wrapped with the last
// failure the cancellation did not cause, even without budget left, or the bare
// context error. A digest mismatch of a download stays as is.
//
// The progress bar used internally by FetchURL is also available as the public
// NewProgressBar constructor: callers can wrap any io.Reader or io.Writer with the
// same curl-like rendering, for example to show upload progress.
//
// NewProgress builds it from functional options, and WithProgressElements
// selects any subset of the progress line elements, down to none:
//
//	bar := ci.NewProgress(ctx,
//		ci.WithProgressTotal(size),
//		ci.WithProgressElements(
//			ci.ProgressElementElapsed, ci.ProgressElementPercent, ci.ProgressElementETA,
//		),
//	)
//	req.Body = bar.WrapReader(body)
//	resp, err := client.Do(req)
//	if err == nil {
//		resp.Body.Close()
//	}
//	bar.Finish(err)
//
// A canceled context never makes the constructors or the bar methods panic:
// a terminal bar that can no longer be added draws nothing, and Finish
// returns without waiting for progress that will never come.
//
// Functional-option APIs provide context-aware command execution, Git helpers,
// ordered patch application, tar/xz and LZMA2 archives, GitHub release publishing
// over net/http and Telegram Rich Messages with embedded documents.
//
// New calls accept a context followed by With-prefixed options; constructors omit
// it. Missing required options wrap ErrMissingOption.
//
// Existing functions keep their signatures, but options structs may gain fields;
// README.md lists the behavior changes of each release.
package ci

// cspell:ignore LZMA
