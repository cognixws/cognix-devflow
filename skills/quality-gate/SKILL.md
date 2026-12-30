---
name: quality-gate
description: Before you say a change is done — run the Dev flow close, answer the judgement checklist, get one independent review (close's own when extensions.devflow.review is set, else a fresh-context agent), and report PASS or FAIL with its verdict verbatim.
---

# Quality gate

Run this before you call any change done. A failure reported honestly beats
a pass reported falsely. If the project has a skill that adds to this one,
read it next: it names the local commands and rules.

## The mechanical part is one call

Call the Dev flow **close** tool (in a shell: `flow close`). It refuses an
uncommitted tree, runs the checks this change needs (reusing passes on the
same content), applies the project's rules and lists what is still owed. Do
not run the project's tests one by one in twenty turns; when close fails,
fix the cause and close again.

A request for a review only stops after close; it does not authorize a
merge. When integration is authorized, Status and Land show other reviewed
branches ready to land; name the ones to batch in `branches`, keep the run
ID and check each member with Wait.

## The judgement part (read the diff against the main branch)

1. **One logical change?** If not, split it.
2. **New code without tests?** Write them before finishing.
3. **Conditions that change the outcome** (delete, restore, auth, cascade,
   mode, permissions)? A decision table exists and every row is tested or
   named in your report as untested (`decision-table` skill).
4. **New dependency?** Say why in the commit message; no reason, no dependency.
5. **Effect named for every automated step.** "The command exited 0" is a
   return, not a verdict: name how the effect was verified (the field holds
   the text, the event arrived, the file changed).
6. **Docs travel with the code**: behavior changed → the project's
   architecture notes; a boundary crossed (protocol, persistence, security
   model, process) → a decision record (`decision-record` skill).
7. **User-visible change** → a fragment in the changelog folder, never the
   changelog file itself.
8. **Handoff**: one note (`handoff-note` skill), if the project keeps notes.
9. **Interface changed?** Each skill that applies gave its verdict:
   `ui-review` for a screen or its copy, `navigation-review` for a route,
   Back, dialog or cross-section link, `render-perf` for a list, feed, chat
   or stream. One skipped or FAIL → this gate is FAIL.

## Independent review before the report

**First, look at the project's contract.** When `extensions.devflow.review`
is set (for example `{"provider": "review", "on": "close", "require":
"PASS"}`), the **close** tool's review IS the independent review: close asks
for one review of HEAD and completes only when it passes. Do not start
another reviewer: no subagent, no `claude -p`, no agent you create to stand
in for it. Then:

- findings at or above the blocking severity (by default P0–P2) block:
  fix each with a test that fails first, commit and close again;
- a finding below it passes; report it with its note, fix it if cheap;
- report the review's verdict and run id **verbatim**;
- if the review cannot start, report the error verbatim and stop: whoever
  assigned the task decides. Never remove the `review` field to get through.

A second opinion from whoever assigned the task does not replace that
verdict.

**Without `extensions.devflow.review`**, follow the `independent-review`
skill: one agent with a fresh context that did not write the code, given
its fixed brief.

## Report

```
quality-gate: PASS (close ✓ review PASS run <run-id> tests +4 decision-table 6/6 changelog +1)
quality-gate: PASS (close ✓ tests +4 decision-table 6/6 changelog +1; review FIX → 2 fixed, tests +2)
quality-gate: FAIL (close: test failed — CartTotals.half_cent)
quality-gate: FAIL (prose: the blocked line is "Request failed." — rewriting)
```

Below the line, the review's verdict (and run id, when Close reviewed)
and findings, verbatim, and any
finding you dispute with your reason.
