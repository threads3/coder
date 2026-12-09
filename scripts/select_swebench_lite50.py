#!/usr/bin/env python3
"""Generate coder's fixed 50-instance SWE-bench Lite smoke dataset.

The Hugging Face rows API is paginated to at most 100 rows per response, so
this script intentionally downloads the complete 300-row test split before
sampling. Sampling is deterministic: rows are ordered by repository and
instance id, then every sixth row is retained (300 / 6 = 50). That rule is
less convenient than a handwritten list, but it is auditable and cannot drift
because someone edited one entry by hand.

Only fields needed by coder are emitted. In particular, the hidden regression
test patch and evaluation script are not needed to run the agent: grading is
performed later by the official SWE-bench harness, which loads its own copy of
the upstream dataset. The gold implementation patch is retained solely as a
coarse oracle for the "unrelated modification" metric; it is never copied into
the evaluated workspace.
"""

import json
import urllib.request

DATASET = "SWE-bench/SWE-bench_Lite"
API = "https://datasets-server.huggingface.co/rows"
FIELDS = (
    "instance_id",
    "repo",
    "base_commit",
    "created_at",
    "version",
    "difficulty",
    "problem_statement",
    "patch",
)


def download_rows() -> list[dict]:
    """Download every row in the stable test split through the public rows API."""
    rows: list[dict] = []
    for offset in range(0, 300, 100):
        query = (
            f"dataset={DATASET.replace('/', '%2F')}&config=default"
            f"&split=test&offset={offset}&length=100"
        )
        with urllib.request.urlopen(f"{API}?{query}", timeout=60) as response:
            payload = json.load(response)
        rows.extend(item["row"] for item in payload["rows"])
    if len(rows) != 300:
        raise RuntimeError(f"expected 300 SWE-bench Lite test rows, got {len(rows)}")
    return rows


def main() -> None:
    rows = sorted(download_rows(), key=lambda row: (row["repo"], row["instance_id"]))
    selected = rows[::6]
    if len(selected) != 50:
        raise RuntimeError(f"expected 50 selected rows, got {len(selected)}")
    for row in selected:
        print(json.dumps({field: row[field] for field in FIELDS}, sort_keys=True))


if __name__ == "__main__":
    main()
