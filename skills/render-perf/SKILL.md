---
name: render-perf
description: Lists, feeds, chats, streams and anything that redraws on each event or each second — read before the change, measure before and after, and fill the perf-card. Also when someone reports a frozen interface.
---

# Render cost

For a path that renders often or renders a lot, or a memo or selector on
one. Not for a static form. If the project has a skill that adds to this
one, read it next: it names the local measuring command.

## Budget

With realistic data, after the interaction:

| Measure | Budget | Why |
|---|---|---|
| Long tasks | **0** | a task ≥ 50 ms is a frame the person feels |
| Slowest event | **≤ 200 ms** | the "good" limit of interaction to next paint |
| DOM churn | about the size of what changed; a note, not a gate | a list that remounts adds and removes hundreds of elements for one new row |

## How to measure

You need a Chromium browser you can script, on a test instance. Use the
project's command; without one, observe `longtask` and `event` entries with a
`PerformanceObserver` (`durationThreshold: 16`), count added and removed
nodes with a `MutationObserver`, then do the interaction with real input. Not a web interface, or no such
browser: use the platform's own profiler and say which. No measure at all is
`render-perf: UNVERIFIED (<why>)`, said in your report, never a PASS.

- **Realistic data.** An empty list proves nothing: seed hundreds of rows, or
  copy real ones read-only.
- **Main against the branch**, each built from its own clean checkout, on
  the same machine and data.
- **Three runs from a blank page, take the median.** One run is noise. The
  numbers compare before and after; they are not the app's speed elsewhere.
- **Profile in a separate run**, unminified for readable names. Tracing slows
  the main thread, so the verdict comes only from runs without it.
- **A render count is not a verdict.** Framework tools count "mounts" of
  memoized components that never re-rendered.

## perf-card

```
perf-card (<view> · <interaction>, median of 3, main → branch):
1. Long tasks: 0? yes/no (counts)
2. Slowest event ≤ 200 ms? yes/no (ms)
3. DOM churn about the size of what changed? yes/no (+added / -removed)
4. Median script time (a profiled run) within 20% of main's? yes/no (ms; top names)
```

A **no** on 1 or 2 is a FAIL: fix it, or report it with the numbers and do not call the change done.
A **no** on 3 or 4 needs its reason in the card, else it is a FIX.

```
render-perf: PASS (inbox → send, median of 3: 0 long tasks, 61 ms event, +12/-0, script 174 → 96 ms)
render-perf: FAIL (1 new row: +1,240/-1,228 elements — the list remounts)
render-perf: n/a (static form)
```
