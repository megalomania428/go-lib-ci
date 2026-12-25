# AGENTS.md

<!-- cspell:ignore coverprofile covermode -->

## Test coverage

CI (`.github/workflows/repo-test.yaml`) fails the build unless the total statement coverage printed by `go tool cover` is `100.0%`. The value is rounded, so one uncovered statement among thousands still passes: keep every statement covered. Any change that adds or edits code must keep coverage at 100% — new branches (including early returns and error paths) need a dedicated test case, not just a happy-path call.

Before finishing a task, verify locally with the same invocation CI uses:

```bash
go test -race -count=1 -timeout=120s -coverprofile=/tmp/cover.out \
  -covermode=atomic ./...
go tool cover -func=/tmp/cover.out | awk '/^total:/{print $3}'
```

The last line must print `100.0%`. If it does not, `go tool cover -func=/tmp/cover.out | awk '$3 != "100.0%"'` lists the functions below `100.0%`; a function without statements shows `0.0%` there and needs no test. Both commands round, so `awk 'NR > 1 && $2 > 0 && $3 == 0' /tmp/cover.out` is the check that lists every uncovered block.

The gate holds on every Go version of the CI matrix.

## Tests

- Every fix of a defect gets a test that fails on the old code and passes on the new one.
- Tests check the outcome by the error, request counters and events, not by clocks, so a slow host does not change the result.
  - The only upper bound of real time is a hang guard of about 30 seconds; `time.Since(…) <` and windows of real time are not used.
  - What the code decided to wait is told by its log line `==> … failed: …, sleep …`, not by clocks.
  - Lower bounds of real time are allowed, with pauses of 100–500 ms under them.
  - An event is awaited by a loop until the event under the hang guard, not by a sleep of fixed length.
- Tests do not use the internet: HTTP goes to an `httptest.Server`, external programs are fake scripts in the temporary directory of the test.
- A test seam is a package variable, like `var releaseProgressBar = NewProgressBar`, or a field of the options.
- A failed check is not repeated until it passes: a test that passes on a retry is a flaky test.
  - A change that adds or changes tests with sockets, child processes or real time runs `go test -race -count=1 ./...` five times in a row on an idle host without a failure.

## Code style

- Code is formatted by `gofmt`; lines stay within 90 columns, as in the existing code.
- Comments and documentation are in US English. A comment explains why, not what the code does.
- The main Git branch is `master`.
- No changes outside the task, even if formatting there looks wrong. Moving code between files does not change its text beyond what the move needs, so the move shows in the diff.

## Shared building blocks

New and changed code uses only these; modules keep no copies of their own.

- Retries go only through `Retry` in `retry.go`; modules keep no retry loops or retry timers of their own.
  - An operation reports a stop or a pause asked by the server with the shared error types; the pause adds to the backoff and counts toward the budget.
  - A loop that waits for a resource, like the apt lock, sleeps through the shared wait of `retry.go`.
  - The cleanup and upload cycles of `UploadAsset` after a 422 `already_exists` are a bounded repeat outside `Retry`: at most three, without waits, and each request in them goes through `Retry`.
- Retry and watchdog lines are written by `logLine` from `progress.go`, which does not break an active terminal progress bar.
- HTTP goes only through `net.go`:
  - one client constructor with a redirect policy that drops credential headers on a change of origin;
  - the "request never left" check, the response body watchdog, parsing of `Retry-After` and reading of the start of an error body;
  - the API base URL rule, the dialable host check and the header value check.
- GitHub goes only through `GitHubClient`; downloading an asset is its method `FetchRelease`.
- A name that becomes a segment of a path or URL is checked by the one function `validSegment` from `names.go`.
- A file to upload is opened and checked by the one function `openRegularFile` from `names.go`.
