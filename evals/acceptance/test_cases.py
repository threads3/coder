"""Model-free checks for the hidden evaluator. Run from the repository root."""

import tempfile
import unittest
from collections import Counter
from pathlib import Path

import cases


class Fixtures(unittest.TestCase):
    def test_thresholds_and_revision(self):
        summary, late, eligible = cases.tables(42)
        updated_summary, updated = cases.answer(42, revised=True)
        self.assertEqual(len(eligible), 329)
        self.assertEqual(eligible[0], late[0] + ["时限分钟", "是否超时"])
        self.assertEqual([row[:5] for row in eligible[1:] if row[-1] == "超时"], late[1:])
        self.assertEqual(sum(row[-1] == "达标" for row in eligible[1:]), 201)
        self.assertEqual(summary[1:], [
            ["东港", "109", "56", "48.62%", "28400"],
            ["松林", "110", "22", "80.00%", "12164"],
            ["竹园", "109", "49", "55.05%", "18720"],
        ])
        old = {r[0] for r in late[1:]}
        new = {r[0] for r in updated[1:]}
        self.assertEqual((len(old), len(new), len(new - old), len(old - new)), (127, 133, 7, 1))
        self.assertEqual(sum(int(r[2]) for r in updated_summary[1:]), len(new))
        self.assertNotIn("000001", new)
        self.assertIn("000002", new - old)
        self.assertNotIn("000003", old)
        self.assertIn("000004", old)
        self.assertNotIn("000005", old)
        self.assertIn("000006", old)
        self.assertEqual(Counter(r[0] for r in eligible[1:]).most_common(1)[0][1], 1)
        self.assertEqual(len(cases.working(cases.date(2026, 12, 5))), 450)
        self.assertFalse(cases.working(cases.date(2026, 12, 2)))

    def test_grading_does_not_trust_file_presence(self):
        with tempfile.TemporaryDirectory() as temp:
            folder = Path(temp) / "input"
            cases.prepare("sla", folder, 42)
            self.assertFalse(cases.evaluate(folder, 42)["detail.values"])
            summary, late = cases.answer(42)
            (folder / "中心汇总.csv").write_bytes(cases.encoded(summary))
            (folder / "首响报告.html").write_text("<p>placeholder</p>", encoding="utf8")
            detail = folder / "超时清单.csv"
            detail.write_bytes(cases.encoded(late))
            # Interactions and downloads are checked separately in Chromium.
            self.assertTrue(all(cases.evaluate(folder, 42).values()))
            detail.write_bytes(cases.encoded([late[0], *reversed(late[1:])]))
            grade = cases.evaluate(folder, 42)
            self.assertTrue(grade["detail.values"])
            self.assertFalse(grade["detail.order"])
            detail.write_bytes(b'"broken')
            self.assertFalse(cases.evaluate(folder, 42)["detail.schema"])
            detail.write_bytes(cases.encoded(late)[3:])
            self.assertFalse(cases.evaluate(folder, 42)["detail.bom"])
            (folder / "首响报告.html").write_text("user@example.invalid", encoding="utf8")
            self.assertFalse(cases.evaluate(folder, 42)["no-email"])
            (folder / "口径.md").write_text("edited", encoding="utf8")
            self.assertFalse(cases.evaluate(folder, 42)["inputs"])

    def test_different_seed(self):
        self.assertNotEqual(cases.sources(31)["工单.csv"], cases.sources(42)["工单.csv"])
        self.assertEqual(cases.sources(31), cases.sources(31))
        self.assertNotEqual(cases.answer(31), cases.answer(42))


if __name__ == "__main__":
    unittest.main()
