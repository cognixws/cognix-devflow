# Dev flow

The development flow of [COGNIX[WS]](https://cognix.ws) — one worktree per
agent, scoped checks while you work, a close that says what is still owed,
handoff notes, debts that are paid instead of deleted, decision records —
bound to **any stack** by a short contract in your project's `.picode.json`.

The engine never calls `go`, `npm` or `pytest` on its own: your project says
which commands are its checks and which paths make each one run. Everything
else is the same for every repository.

Status: **0.27.1** — the `flow` engine, the agent side (tools for the eight
agent CLIs, craft skills, the background process), the independent review and the **Dev flow**
workspace page (Board, Queue, Checks, Activity), with "Set up with an agent" for a
repository that has no contract yet, and **git protection** per clone
(`flow hooks on|off|check`; turned on from the page). Design:
ADR-0401 in the COGNIX[WS] repository.

## In COGNIX[WS]

Install from Extensions (this repository's URL), turn it on in a workspace,
and choose **Dev flow** in an agent's tools. The agent gets these tools —
each answer ends with the next step:

| Tool | Does |
|---|---|
| `status` | Branch, ahead/behind, uncommitted files, the checks this change needs, what is owed, the next step, the checks and closes you can cancel or move, and other branches ready to batch |
| `check` | The checks this change needs, or `full=true`; waits up to 40 s, else returns a run id |
| `close` | Checks (reusing passes), the project's rules, what is owed and any required review. Use `strict=true` before landing. |
| `land` | Land your checkout, or pass `branch` to land a branch when you created every active agent on it. Pass `branches` to submit a group to a batch queue. The trusted target selects checks for each branch. |
| `wait` | Keep waiting for your own run in this workspace. While it runs, the answer has the check it is at and the last line of that check's log |
| `cancel` | End a check or close, yours or of an agent you created. See [The order of checks and closes](#the-order-of-checks-and-closes) |
| `next` | Move a waiting check or close, yours or of an agent you created, up in the list |
| `debt` | Add a debt to a topic file, or mark one paid |
| `adr` | Seed a decision record with the next free number |
| `guide` | A craft guide's text, for CLIs that load no skills at launch |
| `agents` | The Dev flow block in `AGENTS.md`: missing, older, current or edited by hand; `write` puts the current one in place, never over a person's edit without `force` |

Skills (`quality-gate`, `independent-review`, `handoff-note`, `decision-record`, `decision-table`,
`diagnosing-bugs`, `failure-review`, `ui-review`, `navigation-review`, `render-perf`,
`dev-flow-setup`) ride the launch on the CLIs that take them; nothing is written to your repository. `quality-gate` ends
with one independent review: with `extensions.devflow.review` set, it is
the close tool's review, reported verbatim with its run id;
without it, `independent-review` has the builder hand the diff and a fixed brief to a
fresh-context agent that did not write the code, and reports its findings
verbatim. `ui-review` captures every state once at the surface's primary
width and theme, and both themes at each width only for layout-distinct
states, and runs COGNIX[WS]'s page audit (`browser` verb `audit`) on each;
it also judges every empty, blocked and error sentence. `navigation-review`
covers routes, Back, dialogs and links between sections, `render-perf` what
redraws often. A project can add its own commands and components to any of
them with a skill of its own that names the one it adds to. One more is optional: `query-cost` teaches an agent to give a
project a check of its own that catches expensive queries (SQLite, Postgres,
MySQL); setup offers it only when the repository holds a database, and never
adds the check by itself. Long runs happen in the extension's background process
(`flow serve`), two checks or closes at once unless you choose another number; results stay in the
extension's data folder.

Check can run on uncommitted changes. Only checks that start and finish
on the same clean revision can supply a reusable pass. Dev flow also checks
the checkout between attempts, including after JUnit report cleanup.
Each run writes its logs and changed paths in its own directory under
`picode-devflow/logs` in the shared Git directory.

The **Dev flow page** in the workspace has four tabs. **Board**: the
branches in flight, with a ⋯ menu per branch to run its checks, close it,
land it or open its agent. **Queue**: what runs now and what waits to
run, each with **Cancel** and what waits also with **Next**, the land queue in
order (move a waiting ticket earlier, later or first, or stop it; nothing
passes the ticket holding the target) and the recent verdicts. **Checks**
and **Activity**. The same page, all four tabs, is the **Dev flow** tab of
the bottom dock, where it has no Apps tile: compact there, with the tabs
and the workspace on one row that stays put while it scrolls. A
project without a land command lands through COGNIX[WS]'s Merge, and the tab shows
that queue read only (ordered and stopped on the Merge cards); a project with a land command
and no `queue` shows only the Dev flow's own runs.

The package carries prebuilt engines for Linux and macOS (`bin/`);
elsewhere `bin/flow.sh` builds one with Go on first use.

### Landing

Agents call `land` with no arguments for their checkout. A creator calls
`land` with `{"branch":"feat/example"}` when they created every active agent
on that branch in the same workspace. The person selects their own agents’
branches or unowned branches on the Dev flow Board. Named-branch lands require a project command. Self lands can use
COGNIX[WS] Merge when the project has no command and the workspace permits it.

For example, set `"land":"coordinator"` and
`"landCommand":"./scripts/land.sh {branch}"` inside `extensions.devflow`.
The contract on the target branch controls the mode and must be trusted
in COGNIX[WS]. A land command receives a branch name consisting of letters,
digits, underscores, dots, slashes or hyphens.

| Caller and branch | `agent` | `coordinator` | `both` |
|---|---|---|---|
| Agent omits branch | Admit | Refuse | Admit |
| Creator names a branch owned by their agent | Refuse | Admit | Admit |
| The branch owner names their branch without being its agent's creator | Refuse | Refuse | Refuse |
| Another agent names an owned branch | Refuse | Refuse | Refuse |
| Agent names a branch with no owning agent | Refuse | Refuse | Refuse |
| Person selects a branch with one or more agents they created | Refuse | Admit | Admit |
| Person selects a branch with any agent created by an agent | Refuse | Refuse | Refuse |
| Agent names a branch with multiple agents they all created | Refuse | Admit | Admit |
| Agent names a branch with any agent someone else created | Refuse | Refuse | Refuse |
| Person selects a branch without an owning agent | Refuse | Admit | Admit |

| Admission | Repository queue | Result |
|---|---|---|
| Admit | Empty | Start the run and return position 1 and the run ID |
| Admit | Busy | Join the same FIFO queue for both modes and return position and run ID |
| Refuse | Empty or busy | Return the refusal before creating a run |

Every admitted land call returns immediately with its run ID and position.
Use `wait` to read the result. The requester gets a completion message,
or an Inbox receipt when the person starts the run. On failure a separate
message goes to the branch's live agent when it differs from the requester.
Dev flow delivers these receipts after releasing the queue slot. An
archived agent no longer owns a branch for named-branch landing. Project
commands and checks receive an allowlisted environment with toolchain and
Git settings.

The repository's land command may report structured evidence on a line
starting with `picode-land-result: ` followed by a version 1 JSON object:
`branch`, `status` (landed, failed, conflict, timeout or cancelled),
`revision` (the full promoted hash if available), `reason` on failure,
and optional `gateLog` and `tests`. The full command transcript remains
the run log. Commands without a matching version 1 record keep the
text and log behavior from 0.14.0. Older Dev flow versions keep their
text result and may wait on the first queue position.

Before a project land command runs, Dev flow checks divergent branches for
conflicts using Git 2.38 or later. It names the conflicting paths, including
append-only indexes, so the branch agent can resolve them.

### Landing together

Status and Land ask the trusted target queue which other branches are
ready. A cooperating queue reports the running closes and load while it
waits. For example, a creator can send
`{"branches":["feat/a","feat/b"]}` to Land. Include every selected branch.
One run ID covers the group. Wait returns the individual receipts even
when some members fail. A new request cannot add to an existing run.
Suggestions grant no permission to land a branch.

| Request | Outcome | Test |
|---|---|---|
| Omit selectors or supply one branch | Existing ownership and FIFO rules | TestLandSmokeThroughToolsAndPage |
| One or more names without creator access | Refuse the whole request | TestBatchTools |
| Empty, duplicate or mixed selectors | Refuse before queuing | TestBatchTools |
| Multiple authorized names within the queue limit | One project invocation with all names | TestBatchTools |
| Same pending batch, same requester | Reuse the run ID | TestBatchTools |
| Partial overlap with a pending batch | Refuse before queuing | TestBatchTools |
| Mixed verdicts | Report each to the requester and each failed member to its live owner | TestBatchTools |
| Newer failed close or close from another workspace | Suppress an older green or ignore the other workspace | TestQueueInputLatestClose |

The background process verifies the caller proof and runs `queue.list` in
the primary checkout with `FLOW_QUEUE_DISCOVERY=1`. Its JSON stdin contains
`queued` names and `closes`, the latest successful close summaries in this
workspace (fields `branch`, `workDir`, `head`, `ok`, `verdict`). A later
failed or unfinished close supersedes a green one. The queue checks PASS,
the current tip, clean checkout, mergeability and integration or queue
membership. Return `ready` names, `waiting` text and `batchMax` with the
tickets. Without a positive limit the queue supports single requests only.

For a batch, the trusted `landCommand` runs once from the first named
checkout. Its usual `{branch}` receives that name. Read the full ordered
JSON array from `FLOW_LAND_BRANCHES` and emit a version 1 receipt for each
branch. A missing receipt or failed project command fails the group.
A partial land may leave a successful local revision awaiting a push if
the project only pushes on success.

The background process locks a random `picode-close.*` marker in the
machine gate directory (default `/tmp`) through the review verdict.
Nested commands receive its basename as `PICODE_CLOSE_MARKER` to identify
the close waiting for them. Only a held lock denotes activity.

### Reviewing a workspace contract

Open **Settings → Scripts** to review a workspace’s `.picode.json`. Dev flow
links there from Apps after you choose a workspace. Within a workspace,
**Set up with an agent** is also available when there’s no contract.

| Project state | Action from Apps | Action inside the workspace |
|---|---|---|
| No Dev flow contract | Open Settings → Scripts | Set up with an agent |
| Untrusted | Review in Settings → Scripts | Review in Settings → Scripts |
| Invalid | Open Settings → Scripts | Open Settings → Scripts |

| Workspace contract at check, close or land | Result |
|---|---|
| Trusted | Continue to the usual tool checks |
| Missing | Continue to the usual contract requirements |
| Invalid project file | Report the error |
| Untrusted digest, first refusal | Refuse and file **Review this project's checks** in the Inbox |
| Same workspace and digest already filed | Refuse and name the existing Inbox item |
| New digest or different workspace | File a review for that workspace and digest |
| Inbox write fails | Report the delivery failure and retry on the next refusal |

The same review applies when a land's target contract loses trust. The Inbox
item links to Scripts and compares executable commands when Dev flow can
read the current file and a previously trusted version. The item masks
common inline credentials and points to Scripts for changes beyond the
summary’s size limit. Dedupe records survive a Dev flow restart.

| Host identity and page request | Result for POST /page/run, /page/runs, /page/hooks and /page/queue |
|---|---|
| Host omits `hostApiVersion` or advertises API 29 or below | Released-host behavior |
| API 30 or later and exactly one `X-PiCode-Person: 1` header | Handle the request |
| API 30 or later and missing, different or repeated marker | 403 before workspace lookup or action |
| Host identity request fails | 502 before the action |

Dev flow 0.27.1 requires host API 41 or later. The **Check**, **Close**,
**Land** and **Wait** agent tools send a one-use caller proof to the
background process. The daemon verifies it and returns the agent,
workspace, checkout, tool and arguments. Wait returns `not found` for
unknown runs and runs requested by another agent or workspace. A queue
token alone cannot identify an agent. A process with unrestricted access
to the same operating system account can still interfere with other
processes or steal a live credential.

### The order of checks and closes

The checks and closes of every workspace on the computer are one list, in the
order they were asked for, and two of them run at a time unless you choose
another number. `check`, `close` and
`wait` say which place a waiting one has. Lands are not in the list. The lands
of one repository wait for each other, and for nothing else.

You can choose from 1 to 6 at a time in Dev flow's settings in Extensions
(**Checks and closes at once**). Each one can use most of the computer, so
choose more than 2 only if your projects line up their own heavy work. A save
starts Dev flow's background process again, so a check that is running then
runs again: see [When COGNIX[WS] restarts](#when-cognixws-restarts). Until
the process has read your choice, one run goes at a time.

A project with a line of its own can say in `waitLine` which words its checks
print while they only wait there. While the last line of a check's log has those
words in it, the run lends its place to the next one in the list. When another
line follows, the run goes on without waiting again:

| The run | Its place |
|---|---|
| Its check prints a line with the words | The next one in the list has it, within a second |
| It goes on, and a place is free | It takes that one |
| It goes on, and every place is taken | It runs beside them. The next one in the list starts only when fewer run than there are places |
| It ends or is cancelled while it waits | Nothing changes: it had no place |
| A restart cuts it while it waits | It goes on before the ones in the list |
| The contract on its branch has other words than the trusted one | The trusted one counts |
| Twelve runs lend their place already | It keeps its place, so words that are in every line cannot free all of them |
| It waits for the review | It keeps its place |

## Heavy work in the status bar

COGNIX[WS] shows in its status bar what runs and what waits on this computer.
Dev flow gives it the checks, closes and lands of every project where it is on.

A project with a line of its own knows more: it also has what agents and people
typed by hand. Name the command that lists it in `workLine`, and those rows are
shown instead of Dev flow's:

```json
{ "workLine": "node scripts/gate-line.mjs --json" }
```

It prints one object. `running` and `waiting` have `id`, `tree` and `since` in
each row, and can have `kind` (`land`, `close`, `release` or `other`) and
`label`. A row that waits can also have `why`, `place` and `quiet`:

```json
{ "v": 1,
  "running": [{ "id": "1", "tree": "login-page", "kind": "close", "since": "2026-12-25T10:00:00Z" }],
  "waiting": [{ "id": "2", "tree": "docs", "since": "2026-12-25T10:02:00Z", "place": 1, "why": "slot" }] }
```

| Condition | Result |
|---|---|
| The project's file is not trusted, or a branch has another command | The trusted file counts; without one, Dev flow's own runs are shown. After you withdraw trust, the command can still run for up to a minute |
| Something runs or waits | The command runs every 12 seconds, in the main checkout |
| The line is empty | Every 15 seconds, and when a check, close or land starts or ends |
| It fails, prints something else or more than 1 MB, or takes more than 2 seconds | No rows of that line, and one line in Dev flow's log. Old rows are never kept |
| It leaves a process running | That one is ended too |
| Several workspaces have the same repository and command | It runs once |

So a check must print something when its wait ends. If it stays silent, it runs
beside the others without a place.

**Next** moves a waiting run up. **Cancel** ends one that waits or runs. An
agent uses the tools `next` and `cancel` with the run's ID. The person uses the
Queue tab.

| Who | Can cancel and move |
|---|---|
| The person | Every check and close of the workspace |
| The agent that asked for it | Its own |
| The agent that created that agent, in the same workspace | The created agent's, until that agent is archived |
| Any other agent, and any agent for a run the person started | None. The answer says who can |

| Request | Result |
|---|---|
| Next by the person | The run is the first in the list. |
| Next by an agent | The run passes the agent's own runs and those of agents it created. It stops at the first run of anyone else, and the answer says whose. |
| Next for a run that has started or ended, or for a land | Refused with the reason. |
| Cancel a waiting run | It leaves the list. |
| Cancel a running one | Its check gets 3 seconds to stop and is then killed, with the processes still linked to it. The next run starts when nothing of it is left. |
| Cancel after the run ended | Refused. The result stays. |
| The run ends and is cancelled at the same moment | The first of the two that was saved counts. |
| Cancel a land | Refused. In a project with a land queue, the person stops a waiting land on the Queue tab or on its Merge card. |

A cancelled run has no result: it is neither a pass nor a failure, and nothing
is tried again. Whoever waits for it is told who cancelled it. Checks that had
already passed stay valid for the same content. COGNIX[WS] cannot stop a review
that a close asked for: it goes on, and the next close of the same commit reads
it, whatever it says. If the close was writing generated files, the next close
of that checkout writes them again, unless somebody changed them. A close that
was killed, or cancelled before it went on after a restart, may not have noted
what they looked like. The next one then leaves them alone, says that there are
uncommitted files and ends.

### Independent review

Dev flow answers the check `review`. COGNIX[WS] chooses the reviewer from
your settings, copies the work into a read-only session of a new Codex or
Claude Code agent and takes the verdict from that session alone. Dev flow
writes the brief and asks for the launch. Its process cannot give a
verdict, also when its own Close asked for the review.

Choose Reviewer 1 and Reviewer 2 in Dev flow's settings in Extensions.
Reviewer 2 reviews only when Reviewer 1 cannot. With nothing saved, Codex
reviews first and then Claude Code, each with its own default model. A review
uses that CLI's model quota. Where these settings are text fields, type the
values as they are here:

| Field | Values |
|---|---|
| Reviewer | `codex` or `claude-code`. Reviewer 2 can be empty: no second reviewer |
| Model | A model name that CLI accepts, or empty for its default |
| Effort for `claude-code` | `low`, `medium`, `high`, `xhigh`, `max`, or empty for its default |
| Effort for `codex` | `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, `ultra`, `persistent`, or empty for its default. Not every model takes every one |

COGNIX[WS] skips a reviewer whose CLI or effort is not in this table, and
Reviewer 2 reviews instead. When neither can review, Close says why.

A review starts in two ways:

- **Close**, when the project's contract asks for it (below).
- **`request_review`**, for an agent with the **Request review** tool on. It
  reviews a Git change, an artifact version, a file or a text, and needs no
  contract.

| Extensions on in the workspace | Who reviews |
|---|---|
| Dev flow 0.22 or later, with or without the Review extension | Dev flow |
| Dev flow 0.22 or later, and another extension with a Git review of its own | That extension alone |
| Dev flow 0.21 or earlier, and Review | Review |
| Dev flow 0.21 or earlier alone | Nobody: a Close that requires review stays incomplete |

Where another extension reviews, Dev flow gives no review at all: not of
artifacts, files or text either, even when that extension reviews only Git
changes. Turning it off brings Dev flow's reviews back.

The update to 0.22 copies the reviewers and the **Request review** choices
from the Review extension when it is installed. Keep Review installed until
then: removing it deletes its saved reviewers.

### Require a review at Close

To make Close wait for a review, add this field inside `extensions.devflow`,
commit the change and trust the project in **Settings → Scripts**.

```json
"review": {"provider": "review", "on": "close", "require": "PASS"}
```

The default `blockOn` is `["P0","P1","P2"]`. To block minor findings too,
set `"blockOn":["P0","P1","P2","P3"]` inside `review`, then review and
trust the change in Settings → Scripts. Omitting a required severity,
adding another value or repeating one is an error. Dev flow files project
trust notices in **Needs you** and names the workspace in each title when available. Only Trust in Settings grants trust.

`provider` names the check, not the extension: `review` is the one Dev flow
gives, and contracts written for the Review extension keep working. To use
another extension's Git review, put its ID there.

Each attempt can use model quota. The person can start Close on the Board
for a worktree with one builder. The agent's Close tool uses its own
checkout. After 40 seconds, use **wait** with the returned Dev flow run ID.
A close of a commit that already has its PASS reads that PASS again, if the
builder is the same and no newer review of the commit said otherwise. If
COGNIX[WS] cannot read it, Close stops and asks for no other review. A close
of a new commit asks for a new review.

To have the review before the slow checks, mark them with
`"after": "review"`:

```json
"checks": {
  "vet": {"run": "go vet ./...", "when": ["**/*.go"]},
  "test": {"run": "go test ./...", "when": ["**/*.go"], "after": "review"}
}
```

Close then runs `vet` and the project's rules, asks for the review, and runs
`test` only after a PASS. A FIX costs no slow check. Once one check carries the
mark, the full gate's command waits too, and all the checks that do not wait
run before it. **Check** and Land ignore the mark. Dev flow 0.23 and earlier
refuse a contract that has it, so update Dev flow first.

| Situation | Result |
|---|---|
| Field absent | Close runs the usual local checks. |
| Local gate fails or strict mode finds missing documents | Fix the local issue before requesting review. |
| The contract names another extension, and it is on | That extension reviews, not Dev flow. |
| The contract names another extension, it is off, and Dev flow reviews | Close stays incomplete and says so. Use `review`, or check that the extension is installed, reviews Git changes and is on. |
| The contract names another extension, it is off, and a different one that reviews Git changes is on | Close stays incomplete and names both. Name the second in `provider`, or check that the first is installed, reviews Git changes and is on, and turn the second off. |
| The contract says `review`, and another extension that reviews Git changes is on | Close stays incomplete and names that extension. Turn it off, or name it in `provider`. |
| Two other extensions that review Git changes are on | Close stays incomplete and names both. Keep the one in `provider` on and turn the other off. If `provider` names neither, keep one on and name it there. |
| The reviewer cannot start | Close stays incomplete with the host's reason. |
| Review running | Dev flow reads the assigned check from COGNIX[WS] until it finishes or the deadline expires. |
| PASS for the same provider, review ID, Git branch, base and HEAD | Close succeeds after rechecking the trusted project, builder and clean checkout. |
| Checks marked `"after": "review"` | They run after the PASS. Close then rechecks the trusted project, builder and clean checkout once more. |
| One of these checks fails | Close fails. The PASS stays valid for this commit: close again and only what failed runs, with no new review. A fix is a new commit and gets a new review. |
| P3 alone with full coverage | The builder receives the notes. Close passes unless the project also blocks P3. |
| The host reports no target rubric | Close and the Board show “no target rubric”. The review verdict still applies. |
| A stacked change inherits the review limit | The refusal names the branch with the owner decision. |
| Third unsuccessful sealed review | The owner can waive the requirement for this exact revision, allow one more check or hold. Once the owner decides, run Close again. A waiver records “owner waiver” and leaves the branch unmerged. |
| FIX or FAIL | Read the builder's findings, commit the correction and close again. |
| COGNIX[WS] restarts, or does not answer for a moment | Close goes on by itself, and reads the review it already asked for. See [When COGNIX[WS] restarts](#when-cognixws-restarts). |
| Lost trust, changed checkout or no verifiable verdict | Close stays incomplete. Check the project and close again. |
| Standalone CLI with review configured | Run Close through the COGNIX[WS] tool or Board. |

The Board clears the green close when HEAD moves. Activity keeps the
history. This setting leaves Land and Merge requirements unchanged.

### Where the commands run

On Linux with a systemd user manager, the commands of a Check, a Close or a
Land leave the app's service before they start. Each one gets a group of its
own in `picode_gates.slice`, with CPU weight 20 against the app's 100, as
agents have. If the kernel kills one for memory, the app stays up. The group
has no memory setting and no limit. Where there is no such manager, or it
refuses, the command runs inside the app's service as before. `flow check` and
`flow close` in a terminal stay with whoever started them.

### When COGNIX[WS] restarts

A restart stops the background process and starts it again. A Check or a
Close that was queued or running goes on by itself under the same run ID,
so **wait** with that ID still answers.

| At the restart | What happens |
|---|---|
| Queued | It keeps its place in the list, also one that was moved with Next, ahead of every Check and Close asked for later. |
| Cancelled, and still ending | What it left running is ended at the start. The run stays cancelled and does not go on. |
| Checks running | The check that was running is stopped and runs again. Checks that passed are not repeated if all your work is committed. With uncommitted files, or a Check asked for with `--fresh`, they all run again. |
| Generated files being written | Their commands run again, from the start. If somebody changed one of the files meanwhile, Close leaves them alone, says that there are uncommitted files and ends. If the background process and the Close were both killed at that moment, nobody noted what the files looked like: their commands run again, also over a change made since. |
| Review being requested | COGNIX[WS] can take up to 50 seconds to answer the request, and Close cannot tell whether that review started. It asks again. If the first review is running, COGNIX[WS] refuses the second one (host 409) and Close ends incomplete. Wait for the first one to end, then close again, which asks for a new review. One that was recorded but never started ends by itself after 20 minutes. |
| Review running, or finished meanwhile | Close reads that same review. It asks for no second one and uses no other attempt. If the run ends before it could read it, the next close of the commit does. |
| Checks after the review running | Close reads the same PASS, and the check that was running runs again. |
| The branch has a new commit | Close checks the new commit and asks for its review. If the review of the earlier commit is still running, COGNIX[WS] refuses that request and Close ends incomplete. Close again when it has ended. |
| The trusted contract changed | Close stays incomplete. Close again. |
| A Land, queued or running | It ends as interrupted, and its checks stop. A land command that had started is left to finish, because it may be changing the main branch. Look at the main branch before you land again. A new Land waits for that command to end, for up to 2 minutes. |
| Cut three times already, or asked for more than 6 hours ago | It ends as interrupted. Start it again. A PASS it already had still counts for that commit. |

A check has 3 seconds to stop by itself. After that it is killed, with the
processes still linked to it: its children, theirs, and everything in their
process groups. The same happens to it when only the process of its Check or
Close is killed. A process that detached itself from the check, such as a daemon
or a tmux server, is not reached, so end it in the check's own command. A check
that was stopped is not a pass, whatever it answered. If it leaves uncommitted
files in the checkout, Close says so and ends.

A check is never started beside its old copy. What a restart could not stop is
stopped at the next start, which recognises it by its process ID and start
time together. A run waits up to 2 minutes for that. If something that may
belong to the old check is still there, the run ends and names the process
group to look at.

One background process serves a data folder. A second one waits 8 seconds for
the first to end. If it does not, the second one changes nothing, says which
process to stop and ends. This needs a filesystem with file locks: on one
without them, as some network folders are, the background process does not start
and says why. The background process ends by itself when COGNIX[WS] is gone, or
when it finds that another one took over its runs. A land command whose record cannot be written, for example on a full
disk, is not started, and the Land says why.

If COGNIX[WS] stops answering while the background process keeps running,
a Check or a Close waits up to 20 minutes and goes on when it answers. A Land
waits the same way before it starts. After 20 minutes the run ends, saying so.
Cancel ends the wait at once. A review has 21 minutes, plus the time in which
COGNIX[WS] did not answer at all, 20 minutes at most. A review that a Close had
asked for still counts when the Close ends without its verdict: close again, and
it is read.

## Install

```sh
go install github.com/cognixws/cognix-devflow/cmd/flow@latest
```

## The contract

Add a section to `.picode.json` at the root of your repository:

```json
{
  "extensions": {
    "devflow": {
      "flow": 1,
      "checks": {
        "typecheck": { "run": "npm run typecheck", "when": ["apps/**", "packages/**"] },
        "test": { "run": "npm test", "when": ["apps/**", "packages/**"], "junit": "var/junit/*.xml" },
        "e2e": { "run": "npm run e2e", "only": "full" }
      },
      "full": "make ci",
      "everything": ["package-lock.json", "Makefile", ".picode.json"],
      "rules": [
        { "when": ["db/migrations/**"], "need": ["docs/database.md"], "why": "Schema changes update the database notes" },
        { "refuse": ["**/*.xlsx"], "unless": ["fixtures/**"], "why": "Real client data never enters git" }
      ],
      "generated": [{ "run": "npm run openapi", "files": ["docs/openapi.json"] }],
      "modules": ["handoff", "changelog", "decisions"]
    }
  }
}
```

| Field | Meaning |
|---|---|
| `flow` | Contract version; `1` |
| `main` | The branch changes land on (default `main`) |
| `checks.<name>.run` | One shell line, run at the repository root |
| `checks.<name>.when` | Path patterns that make the check run; none means every change |
| `checks.<name>.affected` | Optional command reading changed paths on stdin; its output replaces `{affected}` in `run`. `@go-importers` is built in: the changed Go packages and every package of the module that imports them (tests included); nothing resolved leaves `{affected}` empty |
| `checks.<name>.junit` | Optional JUnit XML report (glob): failing tests are named, a test that passes on the retry is recorded as flaky |
| `checks.<name>.only` | `"full"`: runs only with the full gate |
| `checks.<name>.after` | `"review"`: in a Close that requires a review, runs only once it passed. Without `review` it changes nothing |
| `checks.<name>.timeoutMin` | How many minutes the check has, 1 to 240 (default 45). Out of time, it is killed and does not pass |
| `full` | The full gate's command; without it the full gate is every check. With it, no check can be named `full` |
| `fullTimeoutMin` | How many minutes the `full` command has, 1 to 240 (default 45). Only beside `full`. Dev flow 0.24 and earlier refuse a contract that has it |
| `workLine` | A command that prints the project's own line for heavy work as JSON, for the status bar: see [Heavy work in the status bar](#heavy-work-in-the-status-bar). Dev flow 0.26 and earlier refuse a contract that has it |
| `waitLine` | Words in the last line of a check while its command only waits in a line the project keeps itself, for example `": waiting"`: at most 100 characters, with no tab and no space around them. The run lends its place meanwhile: see [The order of checks and closes](#the-order-of-checks-and-closes). Dev flow 0.25 and earlier refuse a contract that has it |
| `everything` | Paths whose change runs the full gate (lock files, the build file, this contract) |
| `rules` | `when` + `need` (touching these needs one of those; owed before landing) or `refuse` + `unless` (these may not be committed); `why` is the sentence shown |
| `generated` | A command whose output files must be committed |
| `docs` | `notes`, `topics`, `changelog`, `decisions`, `books` folders (defaults under `docs/`) |
| `modules` | `handoff`, `changelog`, `decisions`, `books`, `ui-review`, `review` (requires the `review` field) |
| `review` | Enables review at Close. Supply `provider`, `on` and `require` as shown above. |
| `ui` | Paths whose change owes a UI review (module `ui-review`, which needs `handoff`); default: `.jsx`, `.tsx`, `.vue`, `.svelte`, `.css`, `.scss`, `.html` files. The note carries `uiux-review:` and `visual-review:` lines; `FAIL` stops the close |
| `failure` | The failure-review gate (needs `handoff`): `layers`, each with `name`, `paths` (its code), `boundary` (one line: where its failures stop), `tests` (the files that prove it) and an optional `check` (a command, best a ratchet, that runs as the check `failure-<name>` when the layer is touched). A change to a layer's code owes `failure-review: <layer> PASS (<test>)` in the note with a changed test of that layer, or `n/a — <reason>`; `FAIL` stops the close. Absent, nothing changes |
| `audit` | Defaults for COGNIX[WS]'s page audit (the browser tool's `audit` verb, which `ui-review` runs on each captured state): `minFontPx` (the small-text floor, default 10), `ignore` (up to 20 CSS selectors left out, such as a third-party widget) and `rules` (a subset of `contrast`, `placeholder-contrast`, `clipped-text`, `covered-text`, `clipped-layer`, `tiny-text`, `page-overflow`). The engine only checks their shape |
| `noteMaxLines` | Default 25 |
| `quarantine` | A file of test names (one per line) whose failures do not fail a check |
| `land` | `agent` enables self land, `coordinator` enables named-branch land, and `both` enables both (default). An existing command string containing `{branch}` still means the project's command in `both` mode. |
| `landCommand` | A one-line shell command containing `{branch}`. Both modes use the trusted target contract. Self land runs the command from the primary checkout. Named-branch land runs it from the named worktree. |
| `queue` | The project's own land queue, for the person: `list` prints `{"tickets":[{"ticket","branch","state","ageSeconds"}]}` in order; `move` (with `{ticket}` and `{move}`, which becomes `--front`, `--before <ticket>` or `--after <ticket>`) and `drop` (with `{ticket}`) change one ticket; `red` names a file whose presence means the target's own checks failed and the queue waits. Commands run from the main checkout |

A check's command finds in its environment `FLOW_BASE`, `FLOW_HEAD` and
`FLOW_CHANGED_FILE` (a file with the changed paths), `FLOW_KIND` (`check`,
`close` or `land`) and, when the background process started it, `FLOW_RUN`, the
run's ID. A script can use the last two to order heavy work of its own. They are
a hint: anybody can set them, so they prove nothing. What such a script prints
last is what `wait` shows, on one line of at most 200 characters.

Patterns are relative to the repository root; `**` matches any number of
folders and `*` never crosses a `/`: `*.md` is a root file, `**/*.md` any.
Unknown fields are refused.

**Scope fails safe.** An empty change, a path in `everything`, or a path no
check covers runs the full gate.

## Commands

```text
flow status   [--json]                       where this checkout stands and what is next
flow check    [--full] [--only n] [--fresh]  run the checks this change needs
flow close    [--strict] [--json]            checks, process rules, summary; --strict fails on owed documents
flow validate [--json]                       process rules only
flow scope    [--contract f] [--batch]       the checks a list of paths (stdin) selects
flow debt     --topic t [--pay] <text>       add or pay a debt
flow adr      [--title t] <name>             seed a decision record
flow guide    [topic]                        a craft guide
flow agents   [--write [--force]] [--json]   the Dev flow block in AGENTS.md
flow land                                    the project's own land command
```

| Exit code | Meaning |
|---|---|
| `0` | Passed |
| `1` | A check or rule failed, or Close refused the change |
| `2` | Invalid usage |
| `3` | Documents are still owed with `--strict` |
| `4` | Local checks passed and Close requires hosted review. Run Close through the Dev flow tool or Board. |

Process rules (no stack involved): whitespace errors and conflict markers;
the project's rules; the handoff note `docs/handoff/<date>-<branch>.md` and
its length; an open debt (`- [ ]`) deleted instead of marked paid; a direct
edit of `CHANGELOG.md`; a new decision record without its Boundary line, its
index row or with a duplicate number; generated files left stale.

A check that passed is not run again on the same content: passes are keyed
by the check, the contract's digest and the content of the files its
patterns cover, and recorded only for a clean checkout. Run history lives in
`<git common dir>/picode-devflow/` (logs, passes, flaky tests), shared by
every worktree and never committed.

## License

Apache-2.0.
