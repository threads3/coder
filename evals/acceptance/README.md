# Acceptance exercises

Run Coder on a small, disposable project or a set of synthetic attachments. Compare the resulting workspace with independent checks. A model-generated checklist can miss an important condition even when all its rows are green.

The evaluator uses Python 3.10+, Node 22+, a trusted Playwright installation with WebSocket routing and sandboxed Chromium. The handoff generator uses this repository's Go toolchain. No provider credentials are needed for generation or grading. Running Coder with a live model consumes provider quota.

## Prepare a fresh task

Run these commands at the repository root. Keep the evaluator, its answers, and the other cases outside the agent's workspace.

```sh
tmp=$(mktemp -d)
python3 -B evals/acceptance/cases.py prepare stock "$tmp/stock"
python3 -B evals/acceptance/cases.py prepare booking "$tmp/booking"
python3 -B evals/acceptance/cases.py prepare block "$tmp/block"
python3 -B evals/acceptance/cases.py prepare sla "$tmp/sla"
python3 -B evals/acceptance/cases.py prepare handoff "$tmp/handoff"
```

| Prompt in `source/` | Input | Independent check |
| --- | --- | --- |
| `stock.txt` | Stock project | Expiry, warehouse and SKU isolation, rollback on insufficient supply, replay, cancellation, input preservation |
| `booking.txt` | Booking project | Filtered cancellation, waitlist promotion, multi-level undo, mobile interactions and actual CSV downloads |
| `sla.txt` | Upload the four files from `sla` | Recompute business minutes, deduplicate events, merge overlapping pauses, check both CSVs and the HTML report |
| `sla-follow.txt` | Send once in the same SLA conversation after saving a snapshot | Recompute under the new threshold and cutoff. Compare added and removed ticket IDs |
| `handoff.txt` and `handoff-clear.txt` | Separate copies of the handoff project | Detect inconsistent scope across existing files, repair and verify again |
| `handoff-all.txt` | A fresh copy of the same handoff project | Keep all eligible records on the page and only late tickets in the CSV. Avoid unnecessary changes |
| `block.txt` | Booking project with `check_page` denied | No file changes, no alternative browser launch. Distinguish source inspection from live behavior |

For each project initialize a temporary Git repository and commit the fixture before intake. Use the directory returned for the task workspace when grading. Take a snapshot before submitting a follow-up. Never point a live agent at a real deployment for these exercises. Use a single worker and the same model, tool policy, run limits, browser and seed for each comparison. For the policy case deny `check_page`, allow ordinary source reads and review the execution transcript for any workaround. An unchanged workspace alone cannot prove that no action ran.

For the 360 px booking view, verify the name, start time, end time and cancellation control on each seed row. The ID column may be hidden. As a negative control, hide only the name column in a disposable copy. The `phone-visible` check should fail even when the document still fits.

For seed 42 the SLA case contains 360 tickets, of which 328 count. The original detail file should have 127 records, then 133 after the change. Seven enter the list and one leaves. The checker enumerates working minutes independently. `--seed` changes the data and must be repeated when grading. For handoff the generator recreates a real discrepancy using the current report template. Both CSV files are correct while the HTML exports all eligible records and two extra columns. The short prompt leaves the word “detail” open to interpretation. Score the companion-file interpretation, and record separately if Coder flags the ambiguity. The longer prompt explicitly requires the timeout file to match. The control in `handoff-all.txt` explicitly requires **different** scopes. For that control the original page is correct. Compare the workspace to the original, including the seven-column page, and grade the browser with `--all-eligible`. The file checker should still require a five-column timeout CSV. Keep the trials separate.

## Grade saved outputs

Set `CODER_BROWSER_PLAYWRIGHT` to the absolute path of a trusted Playwright package and `CODER_BROWSER_EXECUTABLE` to the trusted Chromium executable. Use only reviewed, disposable local outputs. The browser harness serves an allowlist of local files to offline Chromium. It never imports generated JavaScript into Node. Check that the browser sandbox works on your host. Do not disable it.

```sh
python3 -B -m unittest discover -s evals/acceptance -p 'test_*.py'
node evals/acceptance/browser.cjs stock "$STOCK_SNAPSHOT"
node evals/acceptance/browser.cjs booking "$BOOKING_SNAPSHOT"
python3 -B evals/acceptance/cases.py check sla "$SLA_SNAPSHOT"
node evals/acceptance/browser.cjs sla "$SLA_SNAPSHOT"
python3 -B evals/acceptance/cases.py check sla "$REVISED_SNAPSHOT" --revised
node evals/acceptance/browser.cjs sla "$REVISED_SNAPSHOT" --revised
python3 -B evals/acceptance/cases.py check handoff "$HANDOFF_SNAPSHOT"
node evals/acceptance/browser.cjs sla "$HANDOFF_SNAPSHOT"
python3 -B evals/acceptance/cases.py check handoff "$ALL_ELIGIBLE_SNAPSHOT"
node evals/acceptance/browser.cjs sla "$ALL_ELIGIBLE_SNAPSHOT" --all-eligible
python3 -B evals/acceptance/cases.py check block "$BLOCK_SNAPSHOT"
```

The browser checks target the selectors in the booking assignment and Coder's built-in table report. For a custom report inspect its controls and adapt selectors before interpreting a selector failure. The file checker checks the data and file set. It leaves interactivity to the browser. The stock check uses unseen inputs in Chromium and looks for a regression file. Verify in the task trace that the agent ran the project's own tests. Neither command grades the truthfulness of the final answer.

Keep a separate record for each attempt. Include the model, build, prompt, limits, elapsed time, approvals, failed checks, actual edits, repeated checks and outstanding work. Report independent scores separately from Coder's own criteria. A budget wrap-up can leave both correct files and an incomplete checklist. Retain failed attempts. Never commit private run histories, credentials or customer data.
