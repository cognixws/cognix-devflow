---
name: ui-review
description: Any change to a screen or its copy (web, phone, desktop, extension panel) — read before the first edit, then judge the result from screenshots you actually read, never from code or JSON. Closes with uiux-review, visual-review and prose-review verdict lines; a FAIL never lands.
---

# UI review

Code review cannot see pixels, and neither can a DOM dump. These verdicts
close a screen change:

```
uiux-review: PASS (what you checked, in one line)
visual-review: PASS (which screenshots, read where; audit: findings)
prose-review: PASS (which sentences you read), or n/a (geometry only)
```

They go in the handoff note (with the contract's `ui-review` module, Close
stops on a missing line or a `FAIL`), or in your reply and the commit
message when the project keeps no notes. A verdict from memory, from a
passing test or from source text is a FAIL. If the project has a skill that
adds to this one, read it next: it names the local commands and components.

## Before the first edit

Read the surface you are changing and the project's design rules (tokens,
components, the product it follows). Hold the change to these:

| Area | The bar |
|---|---|
| Feel | Feedback within 100 ms, nothing freezes silently. Primary actions reachable from the keyboard. |
| Clarity | Advanced options behind a deliberate reveal. A destructive action asks first, names the thing and the consequence, and is reversible where possible. |
| States | Every list and panel has empty, blocked, loading, error and long states. Never a blank well or a "0" badge. |
| Controls | Controls on one row share one height; icon and label stay on one line. An unavailable choice is hidden or says why in visible text, never only in a tooltip. |
| Primitives | The project's component library or native controls before a hand-made widget; say why when none fits. Dialogs become sheets on a phone. |
| Theme | Colours come from tokens, never a new literal. Text contrast ≥ 4.5:1 (large 3:1), measured in both themes. |
| Motion | 100–200 ms. State that takes time shows at once: optimistic, or a skeleton of the real layout, never invented rows. A refetch keeps the last data. Reduced motion removes movement and keeps the fades that mean something. |
| Truth | Streaming shows streaming, stuck says why, unknown says unknown. No fake progress. |
| Overlays | A bar at the top opens them down, one at the bottom opens them up. Short of space, scroll inside; never clip. |

### Copy

Documentation does not live in the interface: no setup essays, architecture,
package specs or file paths. A docs link is a second action, never a
substitute for the sentence.

| Surface | Dose |
|---|---|
| Primary empty, blocked, error, no-results, alert, dialog body | A title, **one sentence** (what is true now, what the action does) and one action that does it |
| Secondary tile, collapsed group, in-row hint | One line and one action |
| Setting whose label is not enough | One sentence: what happens when it is on |
| Welcome, tips, tours | May teach, if dismissible and replayable; never permanent |

Two sentences is the cap. Buttons are a plain verb, one or two words
("Create agent", not "Initialize"). Sentence case, active, no blame, no
"we", no jokes on an error; a technical term that must stay gets a one-line
tooltip. "No items.", "Request failed." or "Error" alone on a primary
surface is a FAIL. In a translated product judge each language on screen: a
label that fits only one of them is a FAIL.

### Slop: what a model reaches for when nobody decided

A shape is refused when it decorates; the same shape carrying a fact is fine.

| Tell | Instead |
|---|---|
| Coloured stripe down one side of a box | Nothing, or tint the whole box or its status word; plain quote bars stay |
| A description under every menu or navigation row | The label; a second line only for live data about that row |
| Card inside a card; shadow + border + tint together; grids of empty cards; a tall empty panel | A divider; one decoration per box; panels that hug their content |
| Gradient text or depth, glow, decorative glass | Solid colour and weight |
| Emoji as icons, stray sparkles, one glyph twice in a row | The icon set, one glyph per meaning |
| A heading that repeats the click ("Continue"); decorative badges ("New") | No heading; a badge only for a fact |
| Spinner as the only loading state | A skeleton, or the last data |
| "Supercharge", "seamless", "world-class", "theater"; runs of "X. No Y."; an em-dash in every sentence | The verb and noun of what it does |

## After the change

1. **Run** it on a throwaway instance with realistic data, never production
   or the person's session. Stop only what you started.
2. **Drive** it in a browser with real clicks. Check the effect, open and
   close twice, dismiss, and reload what should persist.
3. **Capture** the full viewport: the happy state, each empty, blocked and error state, long and many
   for lists (100+ rows, the longest real name, a large number), and each
   overlay open. How many:
   - **Every state once**, at the surface's primary width and theme. Force
     the theme: a headless browser often reports light.
   - **Both themes at each width the surface has** (desktop, and phone at
     390 px) only for a **layout-distinct** state: the main populated state,
     each dialog or sheet, any state whose CSS or structure you changed.
   - **List the layout-distinct states with the reason** for each.
   - **After a fix, re-capture only what the fix changed.**

   Example: 20 states, 15 differing only in words: 15 × 1 + 5 × 4 = 35
   captures, not 80.
4. **Compare**, when the change adds, moves or restyles a control: capture
   its whole region before (main branch) and after, same width, theme and
   data. Ask a fresh reader who gets only the images: *"What looks out of
   place here?"* Quote the answer; fix or answer everything it names. A
   control unlike its siblings, or away from where the app puts that kind of
   action, passes every other check and still looks wrong.
5. **Read** each screenshot as an image, in a subagent when your CLI has
   them, given the images and the change but not the audit's numbers.
   Retake a capture that is blank, cut, still loading or of the wrong
   surface; never judge it. Keep screenshots out of git.
6. **Audit** each state, overlays open. In COGNIX[WS]: `browser` verb
   `audit`, at the capture's width and theme; its defaults are
   `extensions.devflow.audit` in `.picode.json`. Elsewhere: the project's
   own page audit. With neither, measure the contrast of the text you
   changed and write `audit: none`. A finding on what you changed is a
   FAIL, unless the markup carries `data-audit-ok="<rule>: <reason>"`; one
   elsewhere goes in your report. Put the count, and any waiver you added, in the
   verdict line. The audit can add a FAIL, never erase one the image
   shows.
7. **Answer the cards** from the images:

```
visual-card:
1. Every overlay fully inside the screenshot and its container? yes/no
2. Every item readable (nothing cut without an ellipsis, wrapped into sludge, under 10 px, below the contrast bar)? yes/no
3. Every control usable (none covered)? yes/no
4. Double scrollbar, sideways scroll, uneven row, or a hover that paints its parent's colour? yes/no
5. Next click obvious to a newcomer? yes/no
6. Any slop tell? yes/no
7. A control unlike its siblings or out of its usual place? yes/no

prose-card (each string you added or edited, and each empty, blocked, error, no-results, alert or dialog shown):
1. Situation: says what is true now, not a label? yes/no
2. Cause: says why, when not obvious? yes/no
3. Next: names the one action, and the control does it? yes/no
4. Voice: sentence case, no blame, no "we", no unexplained jargon? yes/no
5. Bound: two sentences at most, no essay or path? yes/no
6. Cadence: no stock phrase, no "X. No Y.", no em-dash pile? yes/no
```

   Visual: a **no** on 1–3 or a **yes** on 4, 6 or 7 is a FAIL. Prose: a
   **no** on 1, 3, 5 or 6 is a FAIL; rewrite it now. Report it instead only when
   the product does not know the fact to write.
8. **Fix or FAIL.** Seeing a defect and calling the change done is the one
   thing this review exists to stop. A defect outside your change goes in your report.
   If you cannot capture, write `visual-review: FAIL (UNVERIFIED: <why>)`
   and say so in your report.

```
uiux-review: PASS (empty state: title + sentence + Add; one row height; tokens only)
visual-review: PASS (subagent read 35 shots: 15 states once at 1280 dark; 5 layout-distinct × 1280/390 × dark/light — list: main state; 2 dialogs; empty + error: CSS changed; audit 0 findings; fresh reader: "nothing out of place")
prose-review: PASS (empty + blocked; card 6/6)
```

`prose-review: n/a (geometry only)` when no such string is touched or shown.
