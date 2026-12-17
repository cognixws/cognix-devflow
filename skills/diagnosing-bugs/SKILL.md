---
name: diagnosing-bugs
description: Flaky or failing test, or a hard bug. Reproduce the symptom, isolate the cause and prove the fix.
---

# Diagnosing bugs

adapted from mattpocock/skills (MIT)

Redact secrets before sharing logs, screenshots, URLs or repros. Use
synthetic data. Keep credentials, cookies and private messages out of
fixtures, commits and reports.

## Phase 1 — Build a tight loop that goes red

Write down the trigger, expected result and observed result. Pick the
cheapest repeatable check that exercises the failing path. Run it against
the unfixed code. Check the failure message yourself. A build error, an
unrelated timeout or a test that matches nothing gives no evidence.

Look up the project's checks in `extensions.devflow.checks` in
`.picode.json`. Use `flow check --only <name> --fresh` to run a declared
check without reusing a previous pass. For a shorter loop use the test
runner behind that check with the same environment, flags and fixtures.
If no check is configured, follow the project's test instructions.

- **Test failure** — Select the exact test and confirm it ran. For example,
  in Go use `go test -run '^TestExample$' -count=1 ./pkg/example` with
  the real name and package. For suspected races try `-race` as well.
- **UI** — Start an isolated instance with synthetic data. Wait for the
  relevant control, repeat the user's action and assert the visible effect.
  Use the `ui-review` skill for visual evidence.
- **Regression with known endpoints** — In a disposable worktree verify
  the probe on both revisions, then use `git bisect start <bad> <good>`
  and `git bisect run /absolute/path/to/probe`. Return 0 for good, 1 for
  the symptom and 125 for untestable revisions. Keep the probe outside
  the checkout. Confirm the boundary manually and run `git bisect reset`.

Tighten the loop. Remove one input, setup step or dependency at a time,
rerunning after each cut. Keep the real ordering, callers and data shape
needed to fail. Save the shortest command and the exact assertion.

For flakes, count matching failures per attempt. Vary one factor at a
time (load, concurrency, event order, cold start). Force the suspected
interleaving with a barrier or controlled clock where possible. Measure
again and keep the setup that raises the failure rate. Avoid bisecting
on a single lucky pass. Never mask a flake with retries or weaker checks.

Leave this phase with a repeatable red signal. If blocked, report what
you tried, the missing input and the smallest observation needed next.
Label the diagnosis unconfirmed.

## Phase 2 — Test the cause

List competing explanations and one observation that would rule each
out. Probe the first boundary where they predict different results.
Trace one request or event through it. Change one variable, rerun the
loop and discard explanations that disagree with the observation.
Confirm that controlling the suspected cause switches the symptom on
and off.

## Phase 3 — Fix and prove

Keep a regression test that fails on the original code for the observed
reason. Fix the cause and run the identical loop on the fix. For flakes
report red and green failure counts with the same denominator and stress
conditions. State any remaining uncertainty. Run the affected package or
UI flow and adjacent cases, then the repository gates.

Remove temporary probes and stop only the sessions and services you
started. Report the cause, regression test path, commands and before/after
results.
