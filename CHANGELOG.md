# Changelog

## 0.28.6

- A land no longer runs the checks that the close has just passed. In COGNIX[WS] a contract with `&`, `<` or `>` in a command never matched its own record, so every land ran all of them again before it asked the Merge.
- A land whose folder goes to another branch or a new commit before the Merge is asked stops within seconds and says so. Before, its checks ran to the end on the wrong change. Once the Merge has the request, the folder is free.
- While its checks run, a land says that nothing was asked yet, and no longer "queued at position 1".

## 0.28.5

- A close no longer stops because a branch below yours landed while it ran. The checks stay valid, and a review that passed counts for what is left of the change. The next close of the same commit, or one that goes on after a restart, reads that review too. Before, it ended after the whole wait with "The checkout or its review settings changed", with nothing changed in the folder.
- When something did change, the close says which: main was rewritten, the folder has uncommitted files (and names them), a new commit came, the folder is on another branch, or the review settings changed.

## 0.28.4

- `request_review` tells the workspace's lead that it can ask for a Review of any agent's branch there, by naming the agent in `builder`, while its Ask for Reviews is on. The app decides who may ask, as before.

## 0.28.3

- When a review ends FIX and it was the last attempt, Close and Wait say so: the review, the commit, and that the same commit is not to be closed again. Repair first, then ask for one more attempt. When no attempt was left before the close began, they say that no reviewer read this commit. Status shows the same next step while the branch is still at that commit.

## 0.28.2

- When a branch has no review attempts left, Close shows the reason the app gives: which branch and review stop it, and who decides. Before, it always showed the same sentence.

## 0.28.1

- A new decision record takes a number that no local branch uses. Before, a branch that waited to land and had no worktree was not looked at, and two records could get the same number.

## 0.28.0

- Debts are gone: the `debt` tool, `flow debt`, and the rule that refused a deleted open item. What an agent leaves open, or could not verify, goes in its report to whoever gave it the task. The files under `docs/handoff/open` stay as they are, and are the project's own to keep or delete.
- When the review passes, Close says where its text is: a message to the builder, with any finding that does not block. It asks the builder to name those findings in the report.
- The Dev flow block in `AGENTS.md` is version 4, without the line about debts. Status shows an older one, and `agents` with `write` replaces it.
- The logs of checks and lands older than 14 days are removed when a check starts. They were kept for ever.
- The skills say the same: an untested row, an unmeasured screen or a defect outside the change goes in the report.

## 0.27.1

- A close that ended before it could read what its review said keeps that review: the next close of the same commit reads it, PASS or FIX. Before, it asked for a second one, which could pass and hide a FIX that nobody had seen. It happened after a restart, when COGNIX[WS] stopped answering, and when the time for the review was over.
- While COGNIX[WS] does not answer, a check, a close or a land that is about to start waits up to 20 minutes instead of 2, and goes on when it answers. That time is added to the 21 minutes a review has.
- Cancel ends a check or a close that waits for COGNIX[WS] at once. Before, it kept its place until the wait was over.

## 0.27.0

- COGNIX[WS]'s status bar shows the checks, closes and lands that run or wait on this computer. Dev flow asks for one more permission for it, and needs the COGNIX[WS] that has this item.
- A project with a line of its own for heavy work can show that line there instead: name the command that lists it, `"workLine": "node scripts/gate-line.mjs --json"`. Update Dev flow before you add the field, because earlier versions refuse it.
- Words in `waitLine` are found also when they come late in a long line. At most twelve runs lend their place at once, so words that every line has cannot free all the places.
- A check or close asked for while Dev flow restarts goes to the end of the list. It could pass one that already waited. A run moved with **Next** in those seconds keeps its new place.
- After a cancelled close that was killed while it wrote generated files, or was cancelled before it went on after a restart, the next close no longer writes over what somebody changed since. It says that there are uncommitted files and ends.
- Cancelling a second close of a branch no longer hides an earlier one that passed: the branch is still offered as ready to land.
- The answer to Cancel or Next on a land says that the person can move or stop it only in a project with a land queue.
- The question that asks you to trust the settings names the time limit also when the full gate, or a check, is new.
- The `ui-review` skill lists all three verdict lines at its start: `prose-review` was missing.
- Since 0.25.0, a close also reads the review of an earlier close of the same commit when that one ended while the review still ran, or was cut for good by restarts and the review said FIX. Before, it asked for a new one.

## 0.26.0

- Choose how many checks and closes run at once, from 1 to 6, in Dev flow's settings (**Checks and closes at once**). It stays 2 until you change it. Choose more only if your projects line up their own heavy work.
- A check or a close that only waits in the project's own line lets the next one run meanwhile. Say in the contract which words your commands print while they wait: `"waitLine": ": waiting"`. Update Dev flow before you add the field, because earlier versions refuse it.

## 0.25.0

- Cancel a check or a close, waiting or running: with **Cancel** in the Queue tab, or with the new `cancel` tool. An agent can cancel its own and those of agents it created. The run gives no result and is not a pass, its processes end, and the next one starts when they are gone. Checks that had already passed stay valid, and the next close of the same commit reads a review it had asked for.
- Move a waiting check or close up: with **Next** in the Queue tab, or with the new `next` tool. The person moves it to the front. An agent passes only its own runs and those of agents it created.
- The Queue tab lists the checks and closes that wait, in order. `check`, `close`, `wait` and the Board say which place one has. The order stays through a restart.
- The red button that confirms a stop or a cancel is readable in the dark theme.
- Lands no longer share the two places of checks and closes. A land starts when the one before it in the same repository has ended, whatever else runs.
- While a check runs, `wait` and `status` show which one it is and the last line of its log. `status` lists the runs you can cancel or move.
- A check's command finds `FLOW_RUN` and `FLOW_KIND` in its environment.
- A contract can give its full gate more time: `"fullTimeoutMin": 240` beside `full`, from 1 to 240 minutes. Without it the limit stays 45. Update Dev flow before you add the field, because earlier versions refuse it. The question that asks you to trust the contract names the new limit.
- A Check or a Close that somebody or the kernel killed now says so, with the signal, instead of ending without a reason. So does the log of a check that was killed.
- On the Board, a Close whose last checks were cut short after the review passed says to close again. It said that the checks were waiting for the review.
- `flow close --after-review`, which only the background process uses, is refused in a terminal also when the terminal poses as that process.
- A background process that finds another one took over its runs ends itself. It stayed, and refused everything it was asked.
- The background process does not start on a filesystem without file locks, since 0.23.0. The README now says so.
- Two new skills for any project: `navigation-review` (routes, Back, dialogs, links between sections) and `render-perf` (lists, feeds, chats and streams, measured before and after).
- `ui-review` now covers a whole screen change: how much text each kind of surface takes, a card for the sentences, the full list of slop to refuse, a before and after comparison read by a fresh reader, and what to do without COGNIX[WS]'s page audit. Its verdict lines go in the reply and the commit message when the project keeps no handoff notes.
- `quality-gate` names the skill for each kind of interface change and fails when one was skipped.
- The brief for a review by hand moved from `quality-gate` to a skill of its own, `independent-review`, with the same text. Only a project whose contract has no `review` needs it.
- A project can add its own commands and components to a Dev flow skill with a skill of its own that names the one it adds to.

## 0.24.0

- Close can ask for the review before the slow checks. Mark them with `"after": "review"` in the contract: they run only after a PASS, so a FIX costs none of them. The full gate waits too once a check carries the mark. Update Dev flow before you add the field, because earlier versions refuse it, and trust the changed contract again.
- A check that fails after the review keeps the PASS for that commit. Close again and only what failed runs, with no new review. A close of any commit that already has its PASS from the same builder reads it instead of asking again, unless a newer review of that commit said otherwise. If the PASS cannot be read, Close stops and asks for no other review.
- After a FIX, the Board names the checks that did not run.
- When only the process of a Check or a Close is killed, Dev flow ends the check it had started before the run ends. Before, that check went on beside the next one.
- A contract with a `full` command can no longer name a check `full`: that check never ran.
- The commands of a Check or a Close run outside the COGNIX[WS] service, in a group of their own with low CPU priority (Linux with systemd). So does the project's land command when Dev flow starts it. They no longer compete with the app for the processor, and one that the kernel kills for memory no longer stops the app. No memory setting is added.

## 0.23.0

- A Check or a Close goes on by itself after COGNIX[WS] restarts, under the same run ID. Checks that passed on committed work are not repeated, and a review already asked for is read instead of asked for again.
- A Land still ends as interrupted, and now says to look at the main branch first. Its checks stop. A land command that had started is left to finish instead of being cut half way, and the next Land waits for it. If Dev flow cannot record the land command, it does not start it.
- When the background process stops, it stops the checks it started, with the processes still linked to them. Before, they kept running in the checkout. A process that detached itself from the check, such as a daemon or a tmux server, is not reached. A check that could not be stopped in time is ended at the next start, before it runs again. A check that was stopped is never a pass, also when it answers the stop with success.
- A check that runs out of time is killed with the processes still linked to it, including commands in a session of their own.
- One background process serves a data folder. A second one waits 8 seconds for the first to end. If it does not, the second one changes nothing, says which process to stop and ends.
- While COGNIX[WS] does not answer, a Check or a Close waits up to 2 minutes instead of ending at once.
- When the contract names an extension that does not review here, Close says what to check instead of assuming it is only off. With several reviewers on, it says which one to keep.

## 0.22.1

- When the contract names an extension that is off and a different one reviews Git changes, Close names both and says which to turn on or off.

## 0.22.0

- Dev flow gives the independent review itself: a new read-only Codex or Claude Code session reviews the change and reports the verdict. Contracts keep `"provider": "review"`, and the Review extension is no longer needed.
- Choose Reviewer 1 and Reviewer 2 in Dev flow's settings. They are text fields in this version: the README lists the values. The page with a picker for each CLI, model and effort comes in a later version. When Review is installed, the update copies its reviewers and its **Request review** choices. Keep Review installed until after the update.
- Agents with the **Request review** tool can ask for a review of a Git change, an artifact version, a file or a text.
- Where another extension with a Git review of its own is on, that extension reviews and Dev flow does not, also for artifacts, files and text. Close says what to change when the contract names a different one.
- The update asks for five new permissions. Requires host API 40.

## 0.21.0

- Status and Land show reviewed branches ready to batch and the queue's wait reason. Send `branches` to Land for one queue position and a receipt for each selected branch.
- Mark executing closes so a cooperating project queue can wait before starting work.

## 0.20.0

- Show “no target rubric” in Close and on the Board when the host reports missing review rules. Name the original branch when it owns the review decision.
- Close accepts minor findings by default and honors a stricter trusted `review.blockOn`.
- Direct the builder to the owner after three unsuccessful attempts. Check a revision-specific owner waiver against the host record.
- Name the workspace on project trust notices in Needs you. Requires host API 38.

## 0.18.0

- Require a recorded PASS at the current Git commit by adding `review` to
  a trusted Dev flow contract. The optional check can use model quota.
- Request the checks permission during install or update. Close and Land
  now verify the agent through the host. Requires COGNIX[WS] extension
  API 35 or later.

## 0.17.0

- Add the `diagnosing-bugs` skill and guide for reproducing failures, isolating causes and proving fixes with the project's checks.

## 0.16.0

- The bottom dock's tab is now the whole Dev flow page, named "Dev flow", in place of the Queue tab: Board, Queue, Checks and Activity, with the tabs and the workspace on one row that stays put. On a COGNIX[WS] whose dock pages have no Apps tile (card 381), the page's tile goes; the workspace's Dev flow page stays.
- A row's menu near the bottom of a short frame opens upward, and switching tab closes it.

## 0.15.1

- Open the workspace's Settings › Scripts from Queue's Review button.
- Show a refused door in the page's alert line instead of swallowing it.
- It needs a COGNIX[WS] core with the dock workspace-door change.

## 0.15.0

- Return the run ID and queue position as soon as Dev flow admits a land request.
- Deliver completion receipts with the validated revision on success and available checks, reasons, and log evidence on failure.
- Publish structured land results on hosts that support them and retain text and log reporting on older hosts.

## 0.14.0

- Land a shared branch by name when the caller created every active agent on it.
- Open workspace Settings → Scripts from blocked Dev flow pages launched from Apps.
- File one Inbox review per workspace and untrusted contract digest when check, close or land is refused. The review compares executable commands, masks common credential formats and keeps large diffs within the Inbox limit.
- Require the relay person marker for page actions when the host advertises API 30 or later. The manifest remains compatible with released hosts.

## 0.13.1

- Identify the land tool caller from the COGNIX[WS] executor so coordinators
  can land branches owned by agents they created from a shared checkout.

### Known limits

Any process running as the same OS user can forge a land request. Land
authorization prevents mistakes between cooperating agents. It provides no
security boundary against a hostile local process.

## 0.13.0

- Land the caller's checkout or a named branch owned by an agent they
  created. The person can select a branch from the Dev flow Board.
- Both modes share a repository queue. Waiting calls receive a position and
  run ID. Completion messages include failure reasons and available logs.
- Set the project landing mode to `agent`, `coordinator` or `both`.
  Configure the project command with `landCommand`. Existing land command
  strings continue to work.
- Report conflicting paths before running a project land command, including
  append-only indexes. Named branch authorization uses Host API 28.
