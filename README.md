# Golang library for CI/CD workflows

<!-- cspell:ignore lzma strconv fprintln getenv println ints unparseable dpkg Errorf goroutines -->
<!-- markdownlint-disable MD010 MD013 -->

[![lib-test](https://github.com/megalomania428/go-lib-ci/actions/workflows/repo-test.yaml/badge.svg)](https://github.com/megalomania428/go-lib-ci/actions/workflows/repo-test.yaml)

## Environment helpers

`EnvDefault`, `ParseIntEnv` and `ParseDurationEnv` read an environment variable and fall back to a default when it is unset or empty, parsing ints and `time.Duration` values respectively and wrapping unparseable input in a descriptive error.

## Download a URL

`FetchURL` downloads a single HTTP/HTTPS URL to a destination path with retries, a low-speed watchdog, optional sha256 verification and the same curl-like progress bar as uploads.

Partial files:

- The partial file `.<name>.part` next to the destination is created private to the owner; one left by an older version becomes private once resumed.
- Retries of one call resume it. A partial file of an earlier call is resumed only with `WantDigest`: without a digest nothing proves that it matches the server file, so it is discarded.
- A 206 reply must start at the partial file size.
- A 416 reply naming that size completes the download with the partial file, which still passes the digest check and the rename; any other 416 discards it.

Errors:

- An invalid URL, a digest other than 64 hex digits in any case and a negative `ConnectTimeout` or `StallLimit` fail before any request.
- A digest mismatch of a file downloaded from the first byte is not retried unless its partial file cannot be removed; after a resume or a 416 reply the download is retried while the context and `MaxRetriesTime` allow.
- An HTTP error status quotes up to 8192 bytes of the response body, and error texts omit the user info, query and fragment of the URL.
- A cancellation seen before the rename returns the context error, wrapped with the last failure it did not cause. A digest mismatch of a file downloaded from the first byte is returned as is even then, unless its partial file cannot be removed.

## Retries and HTTP

`Retry` and `NewHTTPClient` are the building blocks of the network helpers here – downloads, GitHub releases, Telegram and Vault – and can be reused directly for custom retry loops or HTTP clients tuned for CI reliability.

`Retry` waits by the `BackoffOptions` schedule within `MaxRetriesTime`: zero keeps the default of 111 seconds, a negative value disables retries. A pause asked by the server adds to the backoff and counts toward the budget. Each wait is logged as `==> <name> failed: <error>, sleep <wait>, elapsed <spent> of <budget>` without breaking an active terminal progress bar.

The result of `Retry` once the context is canceled:

- Success returns nil, and a failure marked as permanent returns as is.
- Otherwise `Retry` returns `<context error> (last error: <failure>)` with the last failure the cancellation did not cause, even when no budget is left; `errors.Is` finds both.
- With no such failure it returns the bare context error.

`NewHTTPClient` follows at most 10 redirects and, from the first change of origin on, drops `Authorization`, `Proxy-Authorization`, `Cookie` and `X-Vault-Token`. API bases of the GitHub, Vault and Telegram clients follow one rule: HTTP(S) with a host and a valid port, no user info, query or fragment, and no white space, control characters or backslashes anywhere.

## Download a GitHub release asset

`(*GitHubClient).FetchRelease` downloads a named asset from a GitHub release (latest or a tag set by `WithFetchTag`) like `FetchURL`, skipping the download when a local regular file already matches the release digest. `FetchGitHubRelease` is a wrapper over it, where an empty `FetchOptions.Tag` selects the latest release, while an explicit `WithFetchTag("")` is an error.

The asset name and every `/`-separated part of the tag must be a valid path segment, and the asset name cannot hold a backslash. The digest must be empty or `sha256:` with 64 hex digits unless `SkipVerify` ignores it. The asset URL must stay on the API origin without credentials, because the first asset request carries the token. Without a digest, a partial file of an earlier run is removed instead of resumed.

`FallbackToExisting` keeps an existing regular file, never a symlink or a special file, when the lookup or the download fails after retries, including a partial file that cannot be removed. Cancellation, an invalid asset name or tag, a directory error and an invalid digest or asset URL never fall back.

## Molecule test setup

`Prepare` performs the common molecule test bootstrap shared by the raven428 ansible role repositories: fetching the ansible AppImage, resolving `ANSIBLE_ROLES_PATH` and symlinking the role source into it. `MoleculeCreate` and `RunGroup` wrap the corresponding `molecule` CLI invocations, and `CloneRoleRefs` overrides galaxy-installed roles with specific git refs from environment variables.

`Prepare` checks its options before installing anything: `RoleDir`, and `TmpPrefix` when isolated, must be valid path segments, `HomeDir` or `HOME` must be set, and tokens are trimmed. An isolated directory is created new with mode 0700; an existing one is an error and is left alone. A relative `SourceDir` is linked by its absolute path.

`MoleculeCreate` and `RunGroup` need `Scenario` and `LogBase`, and the `RunGroup` tag cannot hold `/` or NUL. `CloneRoleRefs` checks every reference before it changes anything, clones through `GitClone` and leaves the repository URL out of its errors.

## Ensure apt packages

`EnsurePackages` checks the dpkg status database for a list of Debian packages and installs whichever are missing via `sudo apt-get`, serializing concurrent callers through a file lock.

Package names must match `[a-z0-9][a-z0-9+.-]*` without a trailing `-`, and the lock file must be a regular file. The dpkg status is read again once the lock is held, and a package in status `hold ok installed` counts as installed. Canceling the context ends the wait for the lock.

## Read a Vault KV v2 secret

`NewVaultClient` builds a client for the Vault HTTP API, `ParseVaultKVv2Path` splits a `<mount>/<path>/<key>` string into a `VaultSecretRef`, and `(*VaultClient).ReadVaultKVv2` fetches the string value of that key from a KV v2 secret mount.

The token is sent as `Authorization: Bearer <token>` and trimmed, and the mount and every part of the path must be valid path segments. The default client limits an attempt to 30 seconds (`HTTPTimeout`) and response headers to 11 seconds.

`ReadVaultKVv2` retries through `Retry` with the embedded `BackoffOptions`, also over a custom `HTTPClient`: network failures, a broken body of a successful answer, invalid JSON and the statuses 408, 429 and 500-599. It waits `Retry-After` on top of the backoff, and a negative `MaxRetriesTime` disables the retries. A 404 reports the secret as not found, and other statuses fail at once.

## Upload progress

`NewProgressBar` exposes the same curl-like progress bar `FetchURL` uses for downloads, so it can be wrapped around any `io.Reader` for uploads. `Reverse: true` fills the bar right-to-left, matching bytes leaving to the network:

```go
size, err := body.Seek(0, io.SeekEnd)
if err != nil {
  return err
}
if _, err := body.Seek(0, io.SeekStart); err != nil {
  return err
}
bar := ci.NewProgressBar(ctx, ci.ProgressOptions{
  Name:    filepath.Base(pkgPath),
  Total:   size,
  Stderr:  os.Stderr,
  Reverse: true,
})
req.ContentLength = size
req.Body = bar.WrapReader(body)
resp, err := client.Do(req)
if err == nil {
  defer resp.Body.Close()
  if resp.StatusCode >= http.StatusBadRequest {
    err = fmt.Errorf("upload failed: %s", resp.Status)
  }
}
bar.Finish(err)
```

When the stream size is not known yet at bar creation time, pass `Total: -1` and call `SetTotal` once it becomes available — this is how `FetchURL` covers connect/TLS with a wave animation before `Content-Length` arrives.

### Progress line elements

`NewProgress` builds the same bar from functional options: `WithProgressName`, `WithProgressTotal`, `WithProgressStderr`, `WithProgressCIMode`, `WithProgressNoProgressBar`, `WithProgressReverse` and `WithProgressRefreshRate` mirror the `ProgressOptions` fields.

`WithProgressElements` selects any subset of `ProgressElementBytes`, `ProgressElementElapsed`, `ProgressElementSpeed`, `ProgressElementBar`, `ProgressElementPercent` and `ProgressElementETA`. Elements are always drawn in this order; duplicates and unknown values are ignored, and the last `WithProgressElements` wins.

An empty set of elements draws nothing, like `NoProgressBar`. Without `WithProgressElements` the full line is drawn, exactly as by `NewProgressBar`.

```go
bar := ci.NewProgress(ctx,
  ci.WithProgressTotal(size),
  ci.WithProgressReverse(true),
  ci.WithProgressElements(
    ci.ProgressElementElapsed, ci.ProgressElementPercent, ci.ProgressElementETA,
  ),
)
req.Body = bar.WrapReader(body)
resp, err := client.Do(req)
if err == nil {
  resp.Body.Close()
}
bar.Finish(err)
```

In CI logs this prints lines like `0:00:01__97% ETA 0:00:00`: the percentage keeps its three-column padding and the bar, when selected, takes the rest of the 79 columns. Before the first bytes arrive, a wave alone is drawn on every frame for any non-empty set of elements, even if only the percentage and/or ETA are selected.

After the first bytes arrive, while the size stays unknown, the percentage and ETA are hidden, the byte counter shows only the transferred bytes, the bar becomes a wave and a line is printed once per second; in this period nothing is printed when no selected element remains. In a terminal only the decorators of the selected elements are drawn, without a bar unless `ProgressElementBar` is selected.

### Canceled context

Neither `NewProgressBar` nor `NewProgress` panics on a canceled context. For an mpb (terminal) bar, when the context is already canceled as the constructor is called, it returns a bar that draws nothing and starts no goroutines. When the context gets canceled during the call, the constructor returns either such a bar, releasing the mpb goroutines, or a regular bar that may still draw its final line before it stops.

Once the context is canceled, every method of a bar stays safe to call: `WrapReader` and `WrapWriter` keep passing the data through, and `Finish` returns without waiting for progress that will never come. `FetchURL` relies on this when its context is canceled during a download.

In CI logs the renderer may still print frames after the cancellation until its render loop notices it; `Finish` may still print the final line of a transfer that has already printed its progress.

## Functional-option APIs

New APIs accept `ctx context.Context` first and optional `With…` functions for all remaining settings. Constructors do not need a context. Missing required options wrap `ErrMissingOption`, allowing `errors.Is(err, ci.ErrMissingOption)`. Existing positional APIs keep their function signatures; behavior changes of this release are listed under "Incompatible changes in v1.0.9".

### Commands and Git

`RunCommand` inherits the environment and supports working directory, additional environment entries and input/output streams. `CommandOutput` captures stdout, regardless of `WithCommandStdout`, while stderr remains separate.

Errors include the executable and exit status, but omit arguments to avoid exposing credentials. A failed stdin or output stream replaces the non-zero exit status or signal it may have caused, unless the context is done.

The last `PATH` entry of `WithCommandEnv` decides where a name without a slash is looked up, by the `exec.LookPath` rules. External executable names are overridable, including Git, patch and archive tools.

`GitClone` pins a tag or branch, optionally using depth, bare mode and a partial-clone filter. `GitChangedFiles` supports merge-base comparisons and disables rename detection so moves include both old and new paths. It lists paths from the repository root with `--no-relative`, which needs Git 2.28 or newer, and keeps filenames with whitespace through NUL-delimited parsing.

`GitPreviousTag` finds the nearest matching tag reachable from `Ref`, excluding `Ref` itself, with `git describe --tags --abbrev=0 --match <Match> --exclude <Ref> --end-of-options <Ref>`. Git matches `--exclude` against short tag names, so the `refs/tags/` prefix is stripped from that value; another matching tag on the same commit is eligible.

No matching tag, reported by Git as `fatal: No names found` or `fatal: No tags can describe`, returns an empty string without an error; other Git failures remain errors. `GitDiff`, `GitLog` and `GitShow` accept path restrictions and run with `--no-color`, without external diff drivers and, for `GitLog`, without decorations and merge commits.

### Patches and archives

`ApplyPatches` applies regular `.diff` and `.patch` files in directory order and lexical filename order with `patch --batch --forward`; files named exactly `.diff` or `.patch` are skipped. Missing directories and already applied patches are errors; empty directories are allowed. Returned filenames record successful applications before an error.

`ArchiveTarXz` uses `tar` with `xz -T0 -9e`; `Archive7z` uses LZMA2 at maximum compression. Both write a `.part` file next to the output and rename it, so a failure keeps the previous archive, and store the source by its base name, not its absolute path.

Both reject an output inside the source, the source `/`, a missing source and a directory in place of the output before writing; `Archive7z` also rejects a source name starting with `@`. Archive programs and system packages must already be installed; installation belongs to the caller, for example through `EnsurePackages`.

### GitHub releases

`NewGitHubClient` uses `net/http` with GitHub API headers and configurable REST/upload endpoints, HTTP client, backoff, progress and stderr. It checks the options before any request: `owner/name` with ASCII letters, digits, dots, underscores and hyphens, both bases by the rule of "Retries and HTTP", and a trimmed token that is a valid header value.

Release tags and asset names must be valid path segments, a tag in each `/`-separated part. `FindRelease` returns nil for an absent published release, or the lowest-ID matching draft across all pages. A 404 does not tell a missing release from a missing or unreadable repository: `CheckRepository` reads `GET /repos/{repo}` and fails on any unsuccessful response, including 404 and 403.

`EnsureRelease` updates explicitly supplied, differing name/body fields (including empty strings), preserves omitted fields on existing releases and leaves them out when creating a new one. It handles a published-release create race and converges concurrent draft creators by deleting their newer duplicate.

`ListAssets` follows Link pagination; an invalid next link, credentials in it or another origin are errors. `DeleteAsset` and `DeleteRelease` tolerate 404. Errors retain `*GitHubAPIError` for `errors.As`.

`UploadAsset` needs a token and a regular file whose size matches its data; an explicitly empty `WithAssetName("")` is an error. It optionally deletes only matching names, reports reversed upload progress and reopens the file on rate-limit responses (429, or 403 with `Retry-After` or exhausted quota) and on connections never made.

Other upload transport failures, HTTP 408/5xx and unreadable upload responses stop without retrying because the server may already have accepted the asset. With `WithAssetReplace(true)`, a 422 `already_exists` response repeats matching-name cleanup and upload, for at most three upload cycles; without replacement it remains an error.

`Release.Prerelease` marks a release GitHub labels as not production-ready, and `Asset.Digest` holds the GitHub content digest such as `sha256:<hex>`, empty when GitHub has not computed it. `WithGitHubAnonymous(true)` allows an empty token, which sends no `Authorization` header and reads only public repositories; a token that is set is still sent. Without the option an empty token stays an error.

Network failures, 5xx, 408, 429 and rate-limit 403 responses use `Retry`, honoring `Retry-After` and `X-RateLimit-Reset`; other HTTP failures stop immediately. POST requests (release creation and uploads) retry only requests that never left and rate limits: after other transport failures, 408/5xx or unreadable responses GitHub may already have applied them.

The token requires appropriate repository permissions. A draft's unrelated assets are never automatically removed.

### Telegram Rich Messages

`NewTelegramClient` uses `github.com/go-telegram/bot` with getMe disabled. The token may hold only ASCII letters, digits, `:`, `_` and `-`, and the server URL follows the base rule of "Retries and HTTP". Server URL and HTTP client are overridable for mock-server tests. A redirect is returned as is, unless the Transport of a custom HTTP client follows it itself.

`SendRichPost` sends one Rich Markdown post with documents referenced at the end through `tg://document?id=` and uploaded through multipart `attach://` parts. Documents must be regular files; they are reopened on every retry, and duplicate base names get distinct part names. The caller enforces file/media/text limits and decides whether to retry permanent API rejection with fallback text.

Connection failures and unambiguous 429 replies use `Retry`, honoring Telegram `retry_after`; other network, 5xx and response errors stop because the post may already be delivered. Success needs a 2xx reply of at most 1 MiB with `ok: true` and a result object.

API errors retain `*TelegramAPIError` with the description cut to 8192 bytes, and errors and log lines mask the token.

## Incompatible changes in v1.0.9

Function signatures and exported names of v1.0.8 stay, but an options struct that gains fields breaks struct literals without field names. The behavior below changes.

- Vault:
  - `ReadVaultKVv2` now retries by itself, also over a custom `HTTPClient`, and sends `Authorization: Bearer` instead of `X-Vault-Token`.
  - A custom transport that retries or turns statuses into errors must drop both.
    - Otherwise every attempt of that transport repeats inside each Vault retry.
    - A 404 or 403 turned into an error is retried as a network failure until the budget runs out.
  - Keep only TLS settings and the attempt timeout in that transport, or set a negative `MaxRetriesTime` to keep retries of your own.
  - `VaultOptions` embeds `BackoffOptions` and gains `Stderr`, so struct literals without field names no longer compile.
  - The address must pass the base rule of "Retries and HTTP".
- Retries: on cancellation `Retry` returns `<context error> (last error: <failure>)` instead of the bare failure, also when the budget is spent.
  - Compare with `errors.Is`, not `==`.
  - The log line counts server pauses in `sleep` and `elapsed`.
- HTTP: `NewHTTPClient` drops credential headers after a redirect to another origin, and error bodies are quoted up to 8192 bytes instead of 512.
- GitHub: `NewGitHubClient` rejects an invalid repository, base or token before any request, and tags and asset names follow the path segment rule.
  - Changing releases needs a token even with `WithGitHubAnonymous(true)`.
  - The next link of a page must stay on the request origin.
- Release download:
  - A local file is reused or kept only when it is a regular file.
  - A digest that is neither empty nor `sha256:` with 64 hex digits fails unless `SkipVerify` is set.
  - The asset URL must stay on the API origin, and an explicit `WithFetchTag("")` fails.
  - A partial file of an earlier run without a digest is removed.
- `FetchURL`:
  - A negative `ConnectTimeout` or `StallLimit` fails before any request.
  - A partial file is resumed across calls only with `WantDigest`.
  - A digest mismatch of a file downloaded from the first byte stays the error even if the context is canceled meanwhile, unless its partial file cannot be removed.
- Telegram: token and server URL are checked in `NewTelegramClient`, `errors.As` reaches only the masked `*TelegramAPIError`, and documents must be regular files.
  - A redirect is returned as is, unless the Transport of a custom client follows it.
- Commands, packages and archives: `WithCommandEnv` with `PATH` decides the lookup of a command name, package names are checked before apt runs, and archives replace the output only after a successful write.
- Molecule: `MoleculeCreate`, `RunGroup` and `CloneRoleRefs` check their options before any action.
  - `Prepare` checks `RoleDir`, `TmpPrefix`, the home directory and the required token before any install, download or file change; the AppImage name is checked at the download, and an isolated directory must not exist.

## Make release

- clone me:

  ```bash
  git clone --recursive git@github.com:megalomania428/go-lib-ci.git go-lib-ci
  ```

- make tag and send to release:

  ```bash
  git checkout master && git pull
  git tag -fm $(git branch --sho) v1.0.10 && git push --force origin $(git describe)
  ```
