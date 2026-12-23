---
name: independent-review
description: Only for a project whose contract has no extensions.devflow.review — how to get one independent review of a finished change from a fresh-context agent, with the fixed brief to hand it. Where that field is set, the close tool reviews and this is not used.
---

# Independent review by hand

If `extensions.devflow.review` is set in `.picode.json`, stop here: the
**close** tool's review is the independent review.

Your own review misses what a fresh reader finds.
Before you report a change to product code as done, start **one**
independent review. This is not a new gate: it replaces waiting for
whoever assigned the task (a coordinator, a lead, the person) to send a
reviewer. They may still ask for another, and do for anything that
touches a security boundary, real user data or money.

1. **Reviewer**: an agent that did not write the code — a subagent with a
   fresh context, on the strongest model your CLI offers. Not this
   conversation, and not a fork of it.
2. **Given**: the diff range and the brief below, unchanged but for the
   placeholders. Not your conclusions, test claims or summary.
3. **Read-only**: it edits, commits and runs nothing that changes state.
4. **After**: fix each finding with a test that fails first, close again,
   then report with the verdict and findings attached **verbatim**, not
   summarised. A finding you believe is wrong is never fixed silently or
   dropped: it stays in the report with your reason, and the work is not
   done until whoever assigned it decides.
5. **Docs-only changes and study branches** (research, investigation) get
   a fact-check review in the same shape: in the brief, the "Hunt, layer
   by layer:" block and its bullets become "Check each claim in the diff
   against the source it cites and against the code it describes; a claim
   with no source is a finding."
6. **No subagents in your CLI?** Ask the person or the coordinator for the
   review, and wait for it. Reviewing your own change in the same
   conversation is not independent; never call it that.

The brief:

```text
Review <base>..<head> in <checkout>. Read-only: edit, commit and run
nothing that changes state.

Read: git diff <base>..<head>; each changed file in full, not only the
hunks; the callers and the tests of what changed; the architecture notes
and decision records the changed code cites.

Do not trust the builder's claims, commit messages or comments; check the
code. A test passing is not proof: read what it asserts.

Hunt, layer by layer:
- Authorization and scope: who may call this, on which data; a path that
  skips the check; one person's or agent's data reaching another.
- Data loss and silent drops: a write that can be lost, an error that is
  swallowed, a list that is cut without saying so, a migration or restore
  that leaves something behind.
- Double effects: a retry, a second click, a replayed event or two writers
  doing the same thing twice.
- What a person is shown vs what happens: copy, state or a success message
  that does not match the effect.
- Tests that assert mocks: a test that would pass with the code removed,
  or that checks the stub instead of the behaviour.
- Docs that claim more than the code does.

Return:
verdict: PASS | FIX | FAIL
findings, most severe first, each with: file:line, the scenario (input or
state -> wrong result), the fix.
not verified: what you could not check, and why.
```
