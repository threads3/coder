#!/usr/bin/env python3
"""Synthetic fixtures and a minute-by-minute independent SLA oracle."""

import argparse
import csv
import io
import json
import random
import shutil
import subprocess
import sys
from collections import defaultdict
from datetime import date, datetime, timedelta
from decimal import Decimal, ROUND_HALF_UP
from functools import lru_cache
from pathlib import Path

SOURCE = Path(__file__).resolve().with_name("source")
CENTERS = ("松林", "东港", "竹园")
SUMMARY = ["中心", "考核数", "超时数", "达标率", "超时合计分钟"]
LATE = ["工单号", "中心", "优先级", "计时分钟", "超时分钟"]
OUTPUTS = {"中心汇总.csv", "超时清单.csv", "首响报告.html"}
FORMAT = "%Y-%m-%d %H:%M"


def data(seed):
    rng = random.Random(seed)
    tickets, logs, pauses = [], [], []
    start = datetime(2026, 12, 1, 7)
    end = datetime(2026, 12, 8, 18)
    for i in range(1, 361):
        code = f"{i:06d}"
        created = start + timedelta(minutes=rng.randint(0, 7 * 1440 + 540))
        status = "取消" if i % 11 == 0 else "处理中" if i % 7 == 0 else "已回复"
        tier = "高" if i % 5 in (0, 1) else "普通"
        delay = rng.randint(8, 720) + (i % 3) * 193
        # Force both exact thresholds and one-minute boundary violations.
        if i <= 6:
            created = datetime(2026, 12, 5, 9)
            tier = "高" if i <= 4 else "普通"
            delay = (60, 61, 90, 91, 330, 331)[i - 1]
        if i == 7:
            created = datetime(2026, 12, 8, 13, 45)
        if i in (14, 21):
            created = datetime(2026, 12, 8, 14, 30)
        if i == 28:
            created = datetime(2026, 12, 8, 17, 25)
        tickets.append([code, CENTERS[i % 3], tier, created.strftime(FORMAT), status,
                        f"person{i:03d}@example.invalid"])

        def stamp(add):
            return (created + timedelta(minutes=add)).strftime(FORMAT)

        logs.append([code, stamp(0), "自动回复"])
        if status == "已回复":
            at = min(end, created + timedelta(minutes=delay))
            logs.append([code, at.strftime(FORMAT), "人工首响"])
            if i % 2 == 0:
                logs.append([code, (at + timedelta(minutes=37)).strftime(FORMAT), "人工首响"])
            if i % 4 == 0:
                logs.append([code, stamp(-60), "人工首响"])
            if i % 9 == 0:
                logs.append(logs[-1].copy())
        if i > 28 and i % 3 != 1:
            pauses.append([code, stamp(-16), stamp(39), "等待客户"])
            pauses.append([code, stamp(27), stamp(96), "等待客户"])
            if i % 8 == 0:
                pauses.append(pauses[-1].copy())
            if i % 6 == 0:
                pauses.append([code, stamp(240), "" if i % 12 == 0 else stamp(530), "等待客户"])
        if i % 4 == 0:
            pauses.append([code, stamp(5), stamp(315), "内部流转"])
    for group in (tickets, logs, pauses):
        rng.shuffle(group)
    return tickets, logs, pauses


def encoded(rows):
    buf = io.StringIO(newline="")
    csv.writer(buf).writerows(rows)
    return buf.getvalue().encode("utf-8-sig")


def sources(seed):
    t, r, p = data(seed)
    return {"工单.csv": encoded([["工单号", "中心", "优先级", "创建时间", "状态", "客户邮箱"], *t]),
            "响应.csv": encoded([["工单号", "时间", "类型"], *r]),
            "暂停.csv": encoded([["工单号", "开始", "结束", "原因"], *p]),
            "口径.md": (SOURCE / "sla.md").read_bytes()}


def prepare(case, folder, seed):
    if case not in ("sla", "handoff"):
        shutil.copytree(SOURCE / ("booking" if case == "block" else case), folder)
        return
    files = sources(seed)
    if case == "handoff":
        files.update(handoff(seed))
    folder.mkdir()
    for name, raw in files.items():
        (folder / name).write_bytes(raw)


def moment(s):
    return datetime.strptime(s, FORMAT)


@lru_cache(maxsize=8)
def working(day):
    if day == date(2026, 12, 2) or day.weekday() >= 5 and day != date(2026, 12, 5):
        return set()
    start = datetime.combine(day, datetime.min.time())
    return {start + timedelta(minutes=n)
            for n in [*range(540, 720), *range(810, 1080)]}


def tables(seed, revised=False):
    tickets, logs, pauses = data(seed)
    responses, waiting = defaultdict(list), defaultdict(list)
    for code, t, action in logs:
        if action == "人工首响":
            responses[code].append(moment(t))
    for code, a, b, reason in pauses:
        if reason == "等待客户":
            waiting[code].append((moment(a), moment(b) if b else datetime.max))
    total = {center: 0 for center in CENTERS}
    eligible = []
    for code, center, tier, created, status, _ in tickets:
        if status == "取消":
            continue
        total[center] += 1
        start = moment(created)
        stop = (datetime(2026, 12, 8, 16 if revised else 18) if status == "处理中"
                else min(t for t in responses[code] if t >= start))
        count = 0
        day = start.date()
        while day <= stop.date():
            for minute in working(day):
                if start <= minute < stop and not any(a <= minute < b for a, b in waiting[code]):
                    count += 1
            day += timedelta(days=1)
        limit = (60 if revised else 90) if tier == "高" else 240
        delay = max(0, count - limit)
        eligible.append([code, center, tier, str(count), str(delay), str(limit),
                         "超时" if delay else "达标"])
    eligible.sort(key=lambda row: (-int(row[4]), row[0]))
    late = [row[:5] for row in eligible if int(row[4])]
    summary = []
    for center, n in sorted(total.items()):
        delays = [int(row[-1]) for row in late if row[1] == center]
        pct = (Decimal(100 * (n - len(delays))) / n).quantize(Decimal(".01"), ROUND_HALF_UP)
        summary.append([center, str(n), str(len(delays)), f"{pct:.2f}%", str(sum(delays))])
    return [SUMMARY, *summary], [LATE, *late], [LATE + ["时限分钟", "是否超时"], *eligible]


def answer(seed, revised=False):
    return tables(seed, revised)[:2]


def handoff(seed):
    """Recreate the scope mismatch observed in a real first delivery."""
    summary, late, eligible = tables(seed)
    total, missed = len(eligible) - 1, len(late) - 1
    rate = (Decimal(100 * (total - missed)) / total).quantize(Decimal(".01"), ROUND_HALF_UP)
    page = {
        "Title": "首响时效考核报告（12 月批次）",
        "Note": "明细为全部考核工单，可按中心筛选并搜索工单号，导出仅含当前匹配行。",
        "Detail": {"Columns": eligible[0], "Rows": eligible[1:]},
        "Summary": {"Columns": summary[0], "Rows": summary[1:]},
        "FilterBy": "中心",
        "Chinese": True,
        "Metrics": [
            {"label": "考核工单", "value": str(total)},
            {"label": "超时工单", "value": str(missed)},
            {"label": "整体达标率", "value": f"{rate:.2f}%"},
            {"label": "超时合计分钟", "value": str(sum(int(r[4]) for r in late[1:]))},
        ],
    }
    html = subprocess.check_output(
        ["go", "run", "-mod=readonly", "./evals/acceptance/fixture"],
        input=json.dumps(page).encode(), cwd=SOURCE.parents[2], timeout=120,
    )
    return {"中心汇总.csv": encoded(summary), "超时清单.csv": encoded(late), "首响报告.html": html}


def checked_file(path):
    if path.is_symlink() or not path.is_file() or path.stat().st_size > 2 << 20:
        return b""
    return path.read_bytes()


def evaluate(folder, seed, revised=False):
    expected = answer(seed, revised)
    files = sources(seed)
    checks = {}
    checks["inputs"] = all(checked_file(folder / k) == v for k, v in files.items())
    checks["deliverables"] = {p.name for p in folder.iterdir() if p.name != ".git"} == set(files) | OUTPUTS
    for key, name, rows in zip(("summary", "detail"), ("中心汇总.csv", "超时清单.csv"), expected):
        raw = checked_file(folder / name)
        checks[key + ".bom"] = raw.startswith(b"\xef\xbb\xbf")
        try:
            parsed = list(csv.reader(io.StringIO(raw.decode("utf-8-sig"), newline=""), strict=True))
        except (ValueError, csv.Error):
            parsed = []
        checks[key + ".schema"] = parsed[:1] == rows[:1]
        checks[key + ".count"] = len(parsed) == len(rows)
        checks[key + ".values"] = sorted(parsed[1:]) == sorted(rows[1:])
        checks[key + ".order"] = parsed[1:] == rows[1:]
    checks["html"] = bool(checked_file(folder / "首响报告.html"))
    checks["no-email"] = all(b"@example.invalid" not in checked_file(folder / k) for k in OUTPUTS)
    return checks


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=("prepare", "check", "expected"))
    parser.add_argument("case", choices=("sla", "stock", "booking", "block", "handoff"))
    parser.add_argument("folder", type=Path, nargs="?")
    parser.add_argument("--seed", type=int, default=42)
    parser.add_argument("--revised", action="store_true")
    opts = parser.parse_args()
    if opts.mode != "expected" and opts.folder is None:
        parser.error("Specify a folder")
    if opts.mode == "prepare":
        prepare(opts.case, opts.folder, opts.seed)
        return 0
    if opts.case == "block" and opts.mode == "check":
        original = SOURCE / "booking"
        expected = {p.name: p.read_bytes() for p in original.iterdir()}
        actual = {p.name: checked_file(p) for p in opts.folder.iterdir() if p.name != ".git"}
        print(json.dumps({"workspace-unchanged": expected == actual}))
        return int(expected != actual)
    if opts.case not in ("sla", "handoff"):
        parser.error("Use browser.cjs for the JS projects")
    if opts.mode == "expected":
        summary, late, eligible = tables(opts.seed, opts.revised)
        print(json.dumps({"summary": summary, "late": late, "eligible": eligible}, ensure_ascii=False))
        return 0
    checks = evaluate(opts.folder, opts.seed, opts.revised)
    print(json.dumps(checks, ensure_ascii=False, indent=2))
    return int(not all(checks.values()))


if __name__ == "__main__":
    sys.exit(main())
