---
name: handoff-note
description: Write the session's handoff note from the Dev flow close summary — at most 25 lines, facts only. What stays open goes in your report to whoever gave you the task.
---

# Handoff note

Every change that lands leaves one note: `docs/handoff/<date>-<branch>.md`
(the folder and limit come from the project's contract; the close names the
exact file). Write it **from the close summary**, not from memory, and if
your CLI has subagents, in a subagent — never at the peak of a long session.

## The note

```markdown
# <branch> — <one line: what changed>

- What landed: <commits or the behavior, in a line or two>
- Verified: <the checks, the effect you saw, the independent review's verdict and run id (quality-gate)>
- Not verified: <honestly, what nobody looked at>

## Next up
- <one bullet each, only what the next person needs this week>
```

At most 25 lines (the close refuses more). Shipped work is the git log; the
note says what someone needs to continue.

## What stays open

A defect you leave, or something you could not verify, goes in your report to
whoever gave you the task, with its proof: they decide what becomes a task. The
note is for the next person who opens the code, not a list of what is owed. A
fact that outlives this week goes in the project's documentation.
