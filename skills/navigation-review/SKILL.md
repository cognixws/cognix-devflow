---
name: navigation-review
description: A route, a Back control, a dialog or sheet, a tab that changes the address, or a link between sections — read before the first edit, then walk the change and fill the nav-card.
---

# Navigation review

For web, phone and desktop apps. Where the app has no addresses, read
"address" as the entry in its navigation stack and skip the link and reload
checks. If the project has a skill that adds to this one, read it next: it
names the local helpers and the walking script.

## The contract

1. **Back returns to the previous view as it was left** (scroll, selection,
   filters). It follows history; a fixed parent is only for a view entered
   from outside the app (a link, a reload, a new tab).
2. **The system Back closes an open dialog or sheet**: the browser's button,
   the mouse's, Alt+←, Android's gesture. A dialog the address opened closes
   by replacing the address, or Back reopens it in a loop.
3. **A destination pushes; a refinement of the same view replaces** (a
   sub-tab, a sort, a normalised address). One Back always leaves.
4. **A link or a reload opens the same view, whole**, never a blank or a
   dependency on where the person came from.
5. **Leaving for good** (the subject was removed) steps back when the
   previous screen is the parent, else replaces. No dead entry stays.
6. **Back says Back; a breadcrumb names the hierarchy.** A Back that names a
   destination lies when the person came from elsewhere; a control that only
   closes an in-page view may name its list. A breadcrumb step whose page is
   behind the view goes back to it: list → item → the list's step → Back
   leaves the list, never returns to the item.
7. **Focus and scroll come along.** After a route change focus is on the
   view's heading, or the view itself; Back puts a list where it was.

## Route or dialog

| Situation | Choose |
|---|---|
| Something to link, share, reload or come back to | Route |
| Several steps, or more than two fields | Page |
| A short decision about the current view (confirm, rename, pick one) | Dialog |
| The person needs the page underneath while deciding | Side panel, not a modal |
| A dialog that also needs an address | A modal over the route when navigated to, the full page on a link or reload |

Inside a multi-step dialog the system Back goes back one step and undoes
what that step started.

## Walk it, then answer

Walk the running app on a test instance, with the project's script or a
browser you drive; code is not a walk. No way to run it: `nav-review: UNVERIFIED
(<why>)`, said in your report, never a PASS.

```
nav-card:
1. Route or dialog by the table (which row)? yes/no
2. Back from two different entry points returns to each? yes/no
3. A link and a reload open the view; Back then goes to its parent or the entry? yes/no
4. System Back and Esc close the dialog, the address stays, focus returns to its opener (Back inside goes back one step)? yes/no
5. One Back leaves the view afterwards? yes/no
6. Focus lands on the view after a route change? yes/no
7. The list is where it was after Back? yes/no
8. A breadcrumb step to the list, then Back, leaves the list? yes/no
```

Answer n/a, with the reason, for what the change does not have. Any **no**
is a FAIL: fix it, or report it and do not call the change done.

```
nav-review: PASS (card 8/8; walked inbox → item → Back, link + reload, sheet + Back)
nav-review: FAIL (Back from the editor opened from an item lands on the list)
nav-review: n/a (no route, Back, dialog or cross-section link changed)
```
