# Your first task in Coder

Coder is an open-source agent built on [threads3](https://github.com/threads3/threads3). Use the same conversation to work with files, change code and inspect checks. Tasks run on your machine. A remote model provider may receive prompts, tool results and file contents.

## Start the web console

Install Go 1.26 and Git. Linux shell tools require bubblewrap. On macOS they use Seatbelt.

```sh
git clone https://github.com/threads3/coder.git
cd coder
go run ./cmd/coder serve
```

1. Keep the process running and open the [local console](http://127.0.0.1:7788/coder/console/). In a second terminal, run the command on the connection screen. Paste its output into the local token field. Keep the token out of prompts, screenshots and issues.
2. Choose **Set up a model** if prompted. Pick a provider, supply a model name and the credentials it requires, then save and return to Tasks. **Test connection** sends a real request to your selected provider and may incur a charge. You can also use the service environment for credentials.
3. Select **Make a weekly report** and review the example. Leave Project blank to use a fresh workspace. Click **Start task**. Read each approval request before accepting it.
4. Open Results when files appear. Check that the report contains 270 tickets, 220 resolved and an overall rate of 81.5%. Ask Coder to change Wednesday's incoming volume to 130 and recalculate. The expected rate is now 78.6%. Inspect the updated file and check evidence before relying on either figure.

For a local task, you can also attach up to eight nonempty files of up to 2 MiB each. Use disposable samples first. A preview during a running or interrupted task can be incomplete.

Use **Review locally** on an attachment to check UTF-8 text up to 512 KiB before uploading it. Select part of a line or type the exact text. Use Enter or Shift+Enter to inspect each match, then choose **Hide matches** and **Use this copy**. Reopen the edited copy to restore the original if needed. This changes the in-memory attachment only. Reattach and review it again after a refresh.

Only exact, case-sensitive matches are hidden. Check other spellings, filenames, your prompt and any additional attachments separately. Remove a file if you cannot verify its contents. Starting a task uploads the chosen copies to the Coder service and the configured model may see them. Files can already be staged if task creation fails. Editing a file later cannot withdraw a previous upload.

<details>
<summary>See the phone layout for attachment review</summary>

<img src="attachment-review-en.png" width="320" alt="Local preview showing the first of two matching example addresses on line 5">

</details>

Use **⌘ K** on macOS or **Ctrl K** on Windows and Linux to search sessions, filenames and templates. Use the arrow keys and Enter to choose a result. A template adds editable text to your draft and waits for you to send it. On a phone, open the top-left menu to switch sessions. Tap **Review request** to inspect a pending action before deciding.

The Models page identifies the default for new tasks and whether it came from the startup flag, a saved setting or automatic selection. A model chosen for an individual task takes priority.

## Customize the console

Open **Settings** near the bottom of the sidebar. On a phone, open the top-left menu first. Search for **Message timestamps** or **Custom instructions** here or in Quick search. Select a result to focus the control without changing it. Use **Modified** to see your changes, then reset individual settings or a whole section.

- **Appearance** adjusts the theme, interface language, reply size and conversation width. Changing the language reloads the tab. Save edits first and reattach files after reloading.
- **Conversation** offers **Smart** sending. Press Enter to send a single line or Shift+Enter to start a second line. Once your message spans multiple lines, Enter adds a line and `⌘ Enter` or `Ctrl+Enter` sends. Turn off **Show replies as they arrive** to wait for full replies while keeping progress and approvals visible.
- **Personalization** lets you choose a reply language, adjust detail and save up to 1,200 characters of reusable instructions. Click **Save instructions** to apply edits. For example, ask for a table and a one-sentence summary when comparing data.
- **Shortcuts** hides optional entry points. Tasks, permissions and connections stay intact.
- **Services and access** shows the model and approval defaults reported by the service and links to the relevant controls. Task choices and saved project permissions may override these defaults. In team mode, **Team and account** shows the actions available to your role.

On a new text task, expand **My preferences** to review the exact text and choose **Use for this task**. The first message sent to the model includes this text, which can appear in the task and logs. Keep secrets out. Follow-ups, existing conversations and GitHub issues do not get another copy. Removing saved preferences leaves past messages intact.

**Include by default** is off initially. It can preselect preferences for new local tasks or your new team tasks. Choose separately on cloud hosts and restored drafts. When using the SSH forwarding entry point, personalization lasts only for the current connection. Read-only team members only see controls relevant to their access.

Other choices save automatically in this browser for this console address, separately for each team account. If another tab changes the interface language, choose **Reload to apply** when ready.

![Appearance settings with system theme, large replies and wide conversations selected](console-settings-en.png)

## Check the original wording

A long message shows its beginning and end together. Choose **Read full text** to search the original text already loaded for that block. Press Enter for the next match or Shift+Enter for the previous one. The counter includes the line number. **Quote this line** adds the line to your draft. Select a smaller passage to quote just those words. Check the draft before sending it.

**Copy full text** and **Download text** use the original text, without the search highlight, chat controls or surrounding tool records. Attachments remain separate. This view cannot retrieve older messages that the service has not returned.

## Keep the latest requirements visible

In an existing task, choose **Task brief** next to Send. Write the constraints you want to keep, such as “Use 130 for Wednesday, keep solved counts unchanged, deliver weekly.csv.” **Find an earlier instruction** searches admitted inputs from the last 200 messages in this task. For repeated matches it shows the last matching lines first. You can add one line or select a shorter passage. Check it against newer corrections before saving.

**Save brief** stores up to 2,000 characters on the service for this task and thread. People with access to the task can read or update it. Saving alone never starts work. On subsequent sends, the console places the visible version before your current message as ordinary user text. The model is asked to follow your latest corrections. **Skip once** omits the brief from one submission. Removing it leaves previously sent text in place. It grants no permissions and does not change existing queue entries, approvals, separate questions or other tasks.

A change from another window may require review. Compare the versions, then load the latest or finish your edit. Check your pending message before sending it again. If a submission lost its reply, check the receipt first.

API clients can read `brief` in the registered task detail and POST `{thread_id, base_revision, text}` to `/coder/v1/tasks/{id}/brief`. Start at revision 0 and clear with an empty string. To prevent a new submission against an outdated brief, include `thread_id` and `brief_revision` with `/revise`. A stale version returns HTTP 409. The client supplies the entire prompt. The API never inserts the brief automatically.

## Verify several sources

Open **Find in attachments** from the first message or the workspace file list. Choose a saved turn or the current workspace copies. Search for a literal phrase such as “response time”. The search runs locally in the console. The service supplies the text only after you search. Readable files must be UTF-8 text up to 512 KiB each.

- Use the arrows to check other matching lines, for example last quarter and this quarter. **Nearby text** gives context. Choose one line per supporting document. A source saying “not disclosed” can contain the phrase without answering the question.
- **Download notes** saves the selection, line numbers, version and any gaps. **Add to draft** adds only the selected excerpts and the status of other files. Review sensitive text before sending it.
- **Follow up on this file** prepares a draft for one source. You can add the missing data yourself. This is a request to keep other results unchanged. Verify the resulting changes before you accept them.

Changing the search or version starts a new selection. Search reads the copies attached by name at the selected point in time. A workspace copy may have changed since upload. The console checks live text again before using it. When a file is unavailable or its format is unsupported, the result stays distinct from a search with no hits.

## Ask a question while work continues

The conversation and **Ask only** show incoming text as the model writes it. Scroll up to read earlier messages without following the draft. Once the conversation reply is saved you can copy it or start a branch. Very short replies and models that send all their text at once can appear in full.

Open the delivery and permission menus for an explanation of each choice. Use the arrow keys to browse, Enter to select or Escape to close without changing the setting.

Use **Ask only** for a separate explanation, for example “Why is the overall rate different from the mean of three daily rates?” Add the latest reply, your draft or the last explanation if helpful. Review the reference text before sending. Only your question and the reference shown go to the task's model as user input. There are no tools, file access or automatic instructions to the task. This is a separate request and may incur a charge even if you stop waiting.

Close the window and reopen it on the same task to see the last answer. Switching away or reloading clears it. **Quote in task draft** appends the explanation for you to review and send. This feature is available for tasks backed by the connected service's shared SQL store.

API clients can send an authenticated `POST /coder/v1/tasks/{id}/question` with the current `thread_id`, `model`, `question` (up to 4,000 characters) and optional `quoted_context` (up to 8,000 characters). A stale task or model returns a conflict. A timeout does not tell you whether the provider processed the request.

## Change a running task

Use **Send next turn** to wait for the current reply, or **Steer into the current reply** to try to correct the task sooner. The live worker checks for pending instructions before a new model request, after any tool results. The conversation labels the actual delivery path with **Added during this turn** or **Started the next turn**. An in-flight request or tool keeps running. Check the results to see whether your correction was applied. A remotely assigned workspace supports the next-turn option only.

For example, ask for a report based on 120 incoming tickets on Wednesday. While the task is still working, correct that number to 130. If the correction arrives during the turn, the first completed file can already include 130. If a second turn starts, inspect both snapshots. In either case, check the final count of 280 and rate of 78.6%.

If the connection drops after a follow-up, the console looks for a receipt. **Check status** only reads. If the original request is still in flight, **Retry same message** reuses the request ID, text and mode. **Stop checking** cannot recall a message. Sending a new request can repeat the work. The current tab can restore a pending check on reload while signed in. Disconnecting or changing the token clears it. Inspect the task before sending again after signing back in.

API clients can include the current `thread_id` and a fresh `idempotency_key` (16 random bytes encoded as 32 lowercase hex characters) when posting `prompt` and `delivery` to `/coder/v1/tasks/{id}/revise`. Use exactly the same fields for retries. POST just the thread and key to `/coder/v1/tasks/{id}/revise/receipt` to look up that message with the same operator authorization. An absent receipt can still be in flight. A receipt confirms storage of that follow-up only. Check the conversation, tool results and files to verify the outcome. New tasks and external actions have separate lifecycles.

## Continue a task and compare versions

- In **Studio → Preview**, pick the current copy or a saved turn. **Compare** shows changes against the turn you choose. For complete CSV and TSV tables with matching headers and row labels, changed cells show both values. Other text uses a bounded line comparison. If task files change during a comparison, the console keeps both displayed versions until you leave the view or refresh them. The format check covers structure only. Verify totals separately.
- In a complete, format-checked CSV or TSV preview (up to 200 rows including the header and 40 columns), select a header to sum that column. Select another total as the divisor to calculate a percentage. The first record is treated as a header. Rows starting with Total, Subtotal, Grand Total or their supported Chinese equivalents are initially excluded. Check the row count and include them if appropriate. Empty cells, identifiers with leading zeros, formulas and formatted values block a sum. Review the data and the chosen columns separately.
- Use arrow keys inside the table and press Enter to select a cell. **Quote in chat** adds the file, cell, header, value and first-column label to your draft, with long values shortened. Check the content before sending. Switch to the current file or branch from a historical turn to make a change.
- **Download** takes the exact bytes shown in a preview. Text previews are limited to 512 KiB. A larger file can be downloaded separately. The file list marks attachments supplied at intake and shows other files first. **Open results** automatically previews one standalone CSV, TSV, Markdown or plain text output.
- For multiple outputs, choose **Download as ZIP** under **Files** or **Results**, choose a saved turn, select files and review the total. Unzip the download before opening a website so linked assets retain their relative paths. The picker looks at the first 100 paths in the current task manifest. It offers regular files changed from the base in that snapshot, up to 8 MiB each, 50 files and 32 MiB in total. It skips initial attachment names, hidden paths, symbolic links, incompatible names, common credential names and restricted paths. Check the selected contents for private data. Unchanged dependencies of an existing project may still be required.
- API clients can read the authenticated `GET /coder/v1/tasks/{id}/bundle?turn={boundary_entry}`. Send the returned `revision` and an explicit `paths` array as JSON in a POST to the same URL. A stale selection returns a conflict. Refresh the manifest before confirming a new download.
- **Static view** renders a limited subset of HTML and SVG in an isolated frame. Use **Phone width**, **Expand preview** or **Source** to inspect the result. This is a visual check only. Scripts, external resources, links and forms stay disabled. CSS files and raster images must be on the same task's file list and use relative paths inside the page folder. The preview uses the selected turn for those files, with a limit of 12 assets and 2 MiB combined. PNG, JPEG, GIF and WebP files up to 4 MiB can also be previewed directly.
- **Continue editing** adds a file reference to your draft. To keep the current task intact, select an earlier turn and choose **Branch from this turn**. Confirm on the matching reply to start an independent task with that conversation and workspace.
- A new branch starts with a file list from its own checkout. Creating it does not send a message or run a check. Use **Branch start** to inspect the inherited snapshot and **Source task** to go back. For example, branching from the first weekly report retains 120 Wednesday tickets, even after the original task changes it to 130. Later messages, pending requests and drafts stay with their own task. Branching requires a saved turn in an isolated workspace.
- The current tab keeps up to 20 unsent text drafts across refreshes. Reattach files after refreshing. Disconnecting clears drafts.
- In **Studio → Terminal**, search the current branch's command history and output, or filter by outcome. **Ask for a diagnosis** and **Draft a rerun** add a quoted command to the existing draft. Review it before sending. The history itself is read-only. No output is automatically appended. Steps without results and steps that never ran have separate filters.
- After a stop or failure, inspect any files already created. **Prepare a follow-up** fills an empty composer and leaves existing text alone. Review the draft before sending. To change a pending write, edit the path or content under **More options** and choose **Edit and run**.
- Add 20 incoming and 10 resolved tickets for Thursday. Check for 300 received, 230 resolved and 76.7% overall. Under Results, choose the second turn for `weekly.csv` to see the earlier 78.6% without restoring the workspace. Local isolated tasks support historical downloads of regular files up to 8 MiB when a snapshot exists and contains that file.

## Catch a stale percentage

Try these two deliberately inconsistent samples. Attach a copy to a new task and ask Coder to leave it unchanged. Open the attachment in Studio. A green format check only describes the file structure.

- In [weekly-stale.csv](../examples/review-tables/weekly-stale.csv), the console recognizes Received, Resolved and Resolution rate. Cell D5 says 81.5%. The detailed counts give 220 ÷ 280 = 78.6%. Select the cell address to locate the mismatch. **Quote difference** adds just that calculation to the draft for a current file. Review the draft and the source data before requesting a change.
- In [campaign.tsv](../examples/review-tables/campaign.tsv), choose **Check sums or percentages**, then use D (Signup rate) = C (Signups) ÷ B (Visits). D3 should be 24.0%, C5 should be 135 and D5 should be 13.5%. To check only the signup total, choose **Change formula** and **Column sum** for C.

The check runs on the complete preview of the selected version. For a percentage it compares each detail row at the number of decimal places shown, rounding ties away from zero. An overall rate uses the sums of the detail rows, even if the totals in the file agree with each other. A total requires a single labeled final row with no subtotals. Missing values, ambiguous numeric formats and zero denominators can leave individual checks unavailable. Spreadsheet expressions are never executed. Matching arithmetic cannot confirm that your source data or business rule is correct.

## Check proposed writes

In a new task using **Ask**, review a proposed file creation, replacement or exact edit. Switch between **Changes**, **Before** and **After**. **Edit proposal** lets you change the target or the content. Check the scope line, especially for a task running directly in your original folder.

If a file changes while you read it, the console refreshes the comparison and asks you to review again. **Keep changes on other lines** can combine simple, separate line replacements into a draft. Check that draft before confirming. A change detected by the worker after queueing skips that write and records an error. Ask Coder to read the latest file before retrying.

- This applies to conditional `write_file` and `edit_file` policy approvals on a service that owns the live workspace. The service reads regular UTF-8 text up to 512 KiB per side and skips symlinks, protected reads and common credential files.
- Earlier threads, automatic operations, ordinary approvals, shell commands and patches retain their existing rules. The check runs immediately before execution. It does not lock the filesystem against another writer racing that operation.
- API clients can request a preview using an authenticated `POST /coder/v1/tasks/{id}/write-preview` with `thread_id`, `tool` and `args`. Only send `approve_if` or `edit_if` when the pending request offers that decision. Include the returned `condition` unchanged, plus the exact reviewed `args` for `edit_if`. A queue receipt acknowledges submission. Check the tool outcome for execution.

## Deliver a report you can use offline

Attach the source data and explain what to count, what to exclude and who will use the result. For example, “Calculate refunds by store. Save a store summary and a detailed CSV. Give me an offline HTML report with a store filter and downloadable rows. Check the totals against the original.”

Large CSV, TSV and JSON Lines reads show a sample by default. Coder can use a local parser on the complete input. To inspect a specific window, request an explicit offset or line limit. The built-in report takes one UTF-8 detail CSV or TSV and an optional summary file from the top of the workspace. It creates a new HTML file. Existing reports stay intact.

The preview is static. Open the downloaded report to search and filter details. The download button includes all matching pages. The summary stays fixed. **Sharing the HTML shares all embedded rows**, even when a filter is selected. Check totals and identify any unverified figures before sending it on.

## Review acceptance checks

For multi-step work, describe the outcome and the constraints that matter. Try “Verify the existing report against the source records. On desktop and a 360 px screen, filter by store, reset, and compare the full download with details.csv. Fix discrepancies and repeat the checks. Keep the original records.”

Open **Acceptance checks** in the conversation or results. Expand an item to see the observed test output, file evidence or browser steps. Check the actual criteria as well as the score. Missing evidence, a denied action or a later edit can leave a check open even when a file is available. **Draft a recheck** puts the remaining work in an empty composer for you to review. It never sends automatically.

See [how checks work](acceptance.md) for permissions, browser requirements, limits and headless status.

## Continue after a run limit

**Run limit reached** shows the resource and the amount used before Coder gave its closing answer. A single call and the final reply can take usage above the configured threshold. Review the files saved so far. **Draft a continuation** fills an empty composer without sending anything. Edit it and send when ready. An existing draft is preserved. A fresh input starts a new budget.

For headless tasks, the closing text remains available and the command exits with 11. The JSONL result is `blocked` with a reason beginning with `budget_exhausted:`. Use `coder task revise <task-id> --prompt <text>` to send the next instruction.

## Inspect a model call

Open the current agent menu in a conversation and choose **Session logs**. The latest saved reply opens first. Press `/` to filter calls by model, tool or status, then use the arrow keys. On a phone, tap the current call to open the list. Inspecting logs never runs the model again.

**Model input** groups the instructions, messages, tool exchanges and request parameters. **Model output** shows the public reply or proposed tool call. Check **Session events** to confirm whether a tool ran and which arguments were approved. A model response alone does not establish that a task succeeded.

Use **Ctrl F** or **⌘ F** to find text even in collapsed groups. On **Model input**, **Raw** shows the recorded request. On **Model output**, it preserves the original formatting of the assembled reply or tool request. Search and copy use this same output. If no complete output was saved, the viewer says so. Indenting JSON leaves the copied raw text unchanged. Check for private content before sharing. Credentials and private fields are filtered on a best-effort basis, and large captures may be incomplete.

The service keeps up to 40 calls per session for up to seven days, subject to storage limits. You can pause future recording or clear this session’s model logs without deleting the conversation.

## Check an interrupted step

When a tool starts, its result may take a while to arrive. A queued or running task can still be stopped. If the task has stopped and the result is missing, open **Check the last step**. Read the exact command or target and inspect the affected file or external record.

- **Check again** refreshes the status without running the step. Use this when the service is unavailable or the evidence is inconclusive. You can return to chat without making a decision.
- **Effect happened — continue without repeating** records your decision permanently. Include the result under **Technical details and optional result** if later work needs it. Omitting the result replays an empty outcome.
- **Effect did not happen — retry** can run the operation again. Use it only after verifying that the first attempt had no effect.

The console rechecks the run list and the specific attempt before submitting. The worker validates the attempt and writes the decision. A queued decision still needs a worker to finish. If a command partially succeeded, leave it pending until you understand what would be repeated.

## Connect a cloud host

1. On a trusted host, start a separate service with `coder serve --addr 127.0.0.1:7788`. Check the host fingerprint with the provider before trusting it on your computer. The account must allow forwarding.
2. Choose **Cloud hosts** and enter a hostname or IP address, SSH username, SSH port and Coder port. **Save address** optionally remembers those four fields on this device. Choose **Forget host** to remove the entry.
3. On macOS or Linux desktop, pick an identity file or use your default identity or SSH agent. Review the destination in the native confirmation. The browser version gives you a command to run in your own terminal. If the local port is busy, change it and run the updated command before opening the forwarded console.
4. Sign in separately with the host's service token. A forwarded console asks again on reload. After a disconnect, reconnect and inspect the original task before resending anything. Closing the tunnel leaves the remote service running.

To keep using the **same task window**, start the same version of Coder on both machines. Sign in on the forwarded console and choose **Allow a device** from the agent selector. Generate a single-use code, then choose **Local agent → Pair my cloud host** back on your computer. Enter the forwarded local port and the code. Select **Use this host** and review the destination, permissions and attachments before sending. For a project already on the host, check the folder, branch and base commit. For a new clone, review the host and Git URL. Continue the task on the original host, download versioned files, or review and apply a patch separately.

Only pair your own trusted devices. For 30 days a device can read all tasks on that service, start work and approve tool calls. Revoke access on the host. Forgetting an address or closing SSH does not revoke access. The host needs its own persistent service, storage and model access to keep working when your computer is offline. The `--independent-agent` flag records your confirmation of those conditions. See the [self-hosted guide and public-host retest steps (Chinese)](self-hosted-agents.md).

The desktop connector uses [OpenSSH host key verification](https://man.openbsd.org/ssh_config.5#StrictHostKeyChecking) and bypasses SSH config aliases. If a host key changes, verify the new fingerprint with the administrator before reconnecting.

## Work with an existing project

Select **Local agent** or your paired cloud host, then open **Project**. Paste an HTTPS or SSH address such as `https://github.com/threads3/coder.git` and press Enter. If you use the short `git@github.com:threads3/coder.git` spelling, check the expanded SSH URL and press Enter again. Choose **Start task**. For a cloud task, confirm the destination and materials before the transfer.

The selected machine clones the default branch into a new, isolated workspace using its own Git access. Private repositories must already be accessible to that service account without an interactive prompt. Keep credentials, query strings and fragments out of the URL. If the connection drops, check the receipt before retrying. Opening a recent Git URL starts a fresh clone. Reopen the original session to keep working on its changes.

To use a checkout you already have, open **Project** and enter its absolute path on the selected machine. The default task starts in a separate Git worktree. Uncommitted changes from your original checkout are excluded. You can also run the CLI from a checked-out project after configuring your provider.

```sh
go install ./cmd/coder
coder -p "Read the README and identify missing installation steps" --approve-mode plan --output jsonl
```

The task-specific model overrides the service's explicit `--model` flag, followed by the saved default and environment-based selection. Saving a default affects future tasks. Existing sessions keep their recorded model.

See [CONTRIBUTING.md](../CONTRIBUTING.md) for local testing and the [full guide in Chinese](../README.md) for desktop, workers and GitHub issue intake.
