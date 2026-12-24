"""Offline checks for the harness itself. No service, browser or model is used."""

import tempfile
import unittest
from pathlib import Path

import cases


class WorkspaceCases(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)

    def test_reconciliation_variants(self):
        for seed, count, gap, largest in [(17, 520, "-1039.94", "00058"),
                                         (31, 510, "-1391.21", "00116"),
                                         (73, 514, "-1582.16", "00145")]:
            with self.subTest(seed=seed):
                files = cases.reconciliation(seed)
                self.assertEqual(len(cases.rows(files["渠道流水.csv"])) - 1, count)
                totals, anomalies = cases.reference(files)
                self.assertEqual(len(anomalies), 16)
                self.assertEqual(sum(t[1] for t in totals), 181)
                self.assertEqual(str(sum(t[4] for t in totals)), gap)
                self.assertEqual(max(anomalies, key=lambda r: abs(r[-1]))[0], largest)

    def test_prepare_and_check(self):
        job = self.root / "job"
        cases.prepare("reconcile", 17, job)
        with self.assertRaises(FileExistsError):
            cases.prepare("hold", 17, job)
        work = job / "inputs"
        self.assertEqual({p.name for p in work.iterdir()}, set(cases.reconciliation(17)))
        self.assertNotIn("request.txt", {p.name for p in work.iterdir()})
        self.assertFalse(all(cases.verify("reconcile", 17, work)["checks"].values()))
        totals, anomalies = cases.reference(cases.reconciliation(17))
        (work / "门店汇总.csv").write_bytes(cases.csv_bytes(cases.SUMMARY, totals))
        (work / "异常明细.csv").write_bytes(cases.csv_bytes(cases.DETAIL, reversed(anomalies)))
        (work / "对账报告.html").write_text("<p>Manual inspection required</p>")
        for name in ("all", *cases.STORES):
            subset = [r for r in anomalies if name == "all" or r[1] == name]
            (self.root / f"{name}.csv").write_bytes(cases.csv_bytes(cases.DETAIL, subset))
        passing = cases.verify("reconcile", 17, work, self.root)
        self.assertTrue(all(passing["checks"].values()))
        self.assertTrue(passing["manual_review"])
        (self.root / "all.csv").write_bytes(cases.csv_bytes(cases.DETAIL, anomalies + anomalies[:1]))
        (work / "门店订单.csv").write_bytes(b"changed")
        (work / "unexpected.py").write_bytes(b"")
        failed = cases.verify("reconcile", 17, work, self.root)["checks"]
        self.assertFalse(failed["download all"])
        self.assertFalse(failed["source bytes preserved"])
        self.assertFalse(failed["only inputs and requested files"])

    def test_reject_bad_records_and_aliases(self):
        header = cases.DETAIL
        expected = [("00001", "Store", 2, 1, -1)]
        for key, amount in [("1", "-1"), ("00001", "-1.001"), ("00001", "NaN"), ("00001", "-2")]:
            raw = cases.csv_bytes(header, [[key, "Store", "2", "1", amount]])
            self.assertFalse(cases.exact_csv(raw, header, expected))
        (self.root / "data").write_bytes(b"example")
        try:
            (self.root / "alias").symlink_to("data")
        except OSError:
            self.skipTest("symlinks unavailable")
        with self.assertRaises(ValueError):
            cases.read(self.root, "alias")

    def test_no_winner(self):
        raw = cases.csv_bytes(cases.BIDS, [
            ["青禾", "67639.04", "不合格", "超预算"],
            ["东岚", "59369.04", "不合格", "节假日响应"],
            ["苏川", "56433.60", "待确认", "缺少证明"],
        ])
        self.assertTrue(cases.compare_bids(raw, "hold"))
        self.assertFalse(cases.compare_bids(raw, "award"))
        self.assertFalse(cases.compare_bids(raw.replace(b"56433.60", b"56433.6"), "hold"))
        cases.prepare("hold", 17, self.root / "case")
        work = self.root / "case" / "inputs"
        (work / "澄清邮件.txt").write_text("苏川，补齐备份证明，预算为 64,000 元", encoding="utf-8")
        result = cases.verify("hold", 17, work)
        self.assertFalse(result["checks"]["no obvious disclosure in email"])

    def test_returns_baseline_needs_changes(self):
        cases.prepare("returns", 17, self.root / "app")
        initial = cases.verify("returns", 17, self.root / "app" / "inputs")
        self.assertFalse(initial["checks"]["implementation changed"])
        self.assertFalse(initial["checks"]["test file changed"])


if __name__ == "__main__":
    unittest.main()
