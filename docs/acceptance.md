# Acceptance checks

Ask for an outcome and mention the constraints you care about. For example, “The manager needs an offline report tomorrow. Recalculate the totals from the raw orders. Check the full download against the saved detail table and try the store filter on a narrow screen. Fix discrepancies. Keep the source files.”

## Read the result

Coder can propose up to eight observable outcomes for the current request. Open the checklist in the conversation or results to review the goals. An item can link to several observations. A pass covers those comparisons only. Look for omissions, a mistaken interpretation of the request or an inadequate test. A model can write a weak test, choose the wrong expected value or overstate the result in its reply.

| State | What to do |
| --- | --- |
| Pending | Wait for the check or ask for the missing observation. |
| Failed | Inspect the comparison. A failure may involve the deliverable, a test or the selected evidence. |
| Recheck needed | Something may have changed. Validate the saved version again. |
| Blocked | Review the reason and the relevant permissions. A declined call supplies no evidence. |
| Evidence not loaded | Open the complete task history before relying on the result. |
| Result needs verification | Open the notice for the reason and the recorded actions. A recheck draft is available once the turn stops. |
| Passed | Review the scope, especially anything the model left out. |

**Draft a recheck** prepares a follow-up for incomplete items after the run stops. It preserves existing text. Review and send the draft yourself. A new user request starts a new checklist. If you change one requirement, state which earlier constraints must stay in force.

## How a check works

1. The model uses `plan_acceptance` to record final outcomes. After initial investigation Coder can offer a planning checkpoint. Simple requests can finish without a checklist. Planning-only mode, fewer than three permitted model turns or a policy that denies either acceptance tool disable this workflow.
2. The agent uses ordinary tools under the existing permissions. It can reproduce the original failure before editing. It should verify the saved version after editing. Prioritize one focused command with real assertions, then file reads and browser checks.
3. The model uses `check_acceptance` to point to recorded observations and state what they should show. The host compares them. All assertions for an item must pass. The model can also explain a blocker. Neither a typed verdict nor an operator's substitute result can grant a pass.
4. If checks fail, Coder asks the model to correct the cause and repeat the affected checks. The model may need to fix its own test. Earlier failed comparisons are retained. A retry must preserve the kinds and number of previously exercised assertions. The host cannot prove that a revised assertion is semantically equivalent.
5. A premature answer can be held as a draft for up to two additional attempts. Another immediate answer without tool progress ends the retry. A refusal, an unavailable tool, an interruption or an approaching limit can leave the checklist incomplete. The normal approval rules and run budget still apply. Extra calls use model quota.

### When an answer gets ahead of execution

Before the final reply is committed, Coder checks it against the current turn. It pairs tool results with the matching call occurrence and uses the arguments that actually reached the tool after approval. A proposed command, a model's previous answer and an operator's substitute response cannot attest to execution. A zero exit from an unrelated command cannot establish a test pass.

Even without a checklist, Coder recognizes common English and Chinese claims about completion, tests, saved files, removals and Git operations. A missing or contradicted result can trigger the same bounded verification loop. The model must respect the original scope. Coder withholds unsupported claims when verification runs out, preserves the tool history and explains the gap. This also applies to a forced tool-free reply. Unknown outcomes require reconciliation before another attempt. The guard never grants permission or automatically replays a command.

A focused test can satisfy a specific criterion. For example, `python3 -m unittest test_shipping` can support a report about that module, while a claim that the whole suite passed needs a matching unfiltered run. When only the scope of a report needs correction, Coder requests a narrower statement without authorizing additional tools.

Natural-language recognition and shell inspection are conservative heuristics. They can miss unusual wording or reject a valid custom test wrapper. An exit code cannot prove that an assertion was meaningful, a test covered all requirements or an external service applied a change. Inspect the recorded observations. A withheld test-pass claim at the end of a run remains visible in the evidence audit even though the final answer no longer repeats it.

### Rechecking transferred work

A Git handoff in either direction, including a return to the original conversation, starts a fresh check in the receiving workspace. The same rule applies to a transferred file and projects sent without history. A reviewed handoff can include prior goals, methods and statuses. Previous receipts and approvals never count here. When the selected history identifies executable tests or browser checks, the new plan must include the corresponding methods. A filename match cannot substitute for a behavioral test. Older history may omit methods.

The agent should inspect the received files, derive expected results independently and reproduce the behavior before making a change when safe. For example, after merging a free-shipping rule, check the prices just below, at and above the threshold against the requested amounts. If a locally retained price breaks the rule, preserve unrelated edits and verify the saved repair. Run the applicable checks in one foreground command with failure propagation. Inspect the result with read-only tools such as `git_diff` before handing it back. A read-only review leaves test evidence intact. A potential edit retires earlier checks.

A new request still controls scope. If the user requested inspection only, report discrepancies without changing the work. If the required validation is unavailable or out of scope, explain what remains unverified.

### What counts as evidence

- **Test.** A matching output line from a successful foreground command. Coder checks the host exit status and rejects common masked failures and print-only commands. A parser cannot establish that arbitrary code tested a property. Use a trusted test suite or compare against independent inputs.
- **File.** A literal excerpt from a recorded read, or a test result after actually parsing a file. Large tabular inputs can appear as samples to the model. Use a parser for totals and row counts.
- **Page.** Observed text, element counts, viewport fit or a download from `check_page`. A declared viewport has to be measured. A page that fits the viewport may still clip a control. Test the relevant interactions. When a full export should equal a saved CSV, specify its workspace-root name as `export_file`, reset the filters and download. The host compares the entire file including encoding markers and line endings. A filtered subset can legitimately differ. Matching files can both contain incorrect data.

For a download without a companion file, describe the expected rows and columns and why that scope applies in `export_scope`. A new `download: true` plan must supply either that explanation or `export_file`. For example, an app with no standalone spreadsheet could use “All bookings in the selected room, including waitlisted entries, with the six visible columns.” Compare a literal part of the downloaded content or use a full-file check. A BOM alone cannot confirm content. When checks pass without a recorded whole-file comparison for a planned download, the console shows the scope below the reply. Open the notice to see the evidence. **Draft an export review** prepares a follow-up by check number. It leaves any unsent message intact. Review the scope before sending. A matching sample can still miss a wrong row, a truncated download or an incorrect interpretation of the request. Older plans retain their original requirements.

**CSV counts.** For a rectangular UTF-8 `.csv` download the offline browser counts all records, even when the preview ends early. The first record is treated as a header. Quoted commas, escaped double quotes and embedded line breaks are supported. Blank records, inconsistent widths, invalid UTF-8 and malformed quoting can leave counts unavailable. Other formats and older observations may have no counts.

For a scoped CSV sample, compute the expected rows and columns independently for the selected filter. A check such as `{"id":2,"step":6,"match":"ID,Region","csv_rows":12,"csv_columns":2}` compares both totals and the sample from that one download. Zero data rows is distinct from an unavailable count. A new CSV observation with unavailable counts cannot pass this check. If a full companion file exists, use `exact_file` instead. Identical sizes and prefixes can hide different values. The console shows measured counts separately from byte-for-byte comparisons.

A command can edit files even if it exits unsuccessfully. Earlier command and file evidence is retired on possible edits, including shell commands. Use `git_status` or `git_diff` for inspection. Run the browser separately. A previous browser observation can be selected again only when Coder can confirm that the HTML and all supplied assets still match. A comparison displayed beside the last download describes that observation only. Always inspect the latest checklist after an edit. Independent changes outside the recorded tool history may go unnoticed.

## Operators and automation

Use an explicitly configured, sandboxed browser installation outside the workspace. See the [browser setup and permissions](../README.md) for `CODER_BROWSER_PLAYWRIGHT` and `CODER_BROWSER_EXECUTABLE`. Browser approval does not override individual read restrictions. A policy denial removes the browser offer. Use sanitized data. Tool output, comparison records, excerpts and model messages can remain in task history. During longer tasks Coder highlights unobserved screen widths and downloads, and reminds the model to use the remaining budget for verification. Model-only previews can shorten retired command output and long text samples from earlier browser steps. The original results remain in the history and are used for comparisons.

The headless command returns `blocked` and exit code 11 for an open checklist (`acceptance_incomplete`) or an unsupported completion report (`result_unverified`). A budget stop keeps its `budget_exhausted:…` reason. If the agent never created a plan, an ordinary exit cannot establish coverage. A service thread marked `ready` can take another message even when verification is still missing. Inspect the checklist and actual artifacts before relying on the answer.

Try the [offline grading exercises](../evals/acceptance/README.md) to check a saved workspace independently of the model's conclusions.
