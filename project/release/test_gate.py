"""Use synthetic timings so a broken release gate fails CI deterministically."""

import io
import unittest
from contextlib import redirect_stdout

from check import SAMPLES, WARMUPS, compare


class Timings:
    def __init__(self, edit_ms):
        self.edit_ms = edit_ms

    def sample(self, app, task, index):
        if task == "edit":
            # Deliberately slow warmups and one outlier must not affect the median.
            return {"edited": 10 if index <= WARMUPS else self.edit_ms / 1000}
        return {f"{app} {task}": 0.1}


class GateTest(unittest.TestCase):
    def test_short_commands_use_full_sample_count_locally(self):
        counts = {}

        class Short(Timings):
            def sample(self, app, task, index):
                counts[app, task] = index + 1
                if task == "new":
                    return {"hello new": 0.116}
                return super().sample(app, task, index)

        with redirect_stdout(io.StringIO()):
            result = compare([Timings(100), Short(100)], 12, short_samples=SAMPLES)
        self.assertEqual(counts["hello", "new"], SAMPLES + 4)
        self.assertEqual(counts["basic", "build"], SAMPLES + 4)
        self.assertEqual(counts["basic", "edit"], 12 + 4)
        self.assertEqual(result, 1)

    def test_limit_is_inclusive(self):
        with redirect_stdout(io.StringIO()):
            self.assertEqual(compare([Timings(100), Timings(115)], SAMPLES, warmups=WARMUPS), 0)

    def test_single_regression_blocks_release(self):
        with redirect_stdout(io.StringIO()) as output:
            self.assertEqual(compare([Timings(100), Timings(116)], SAMPLES,
                                     warmups=WARMUPS, show_spread=True), 1)
        self.assertIn("+16.00% FAIL", output.getvalue())
        self.assertIn("middle 50%", output.getvalue())

    def test_missing_measurements_block_release(self):
        class Incomplete(Timings):
            def sample(self, app, task, index):
                return {} if index == WARMUPS else super().sample(app, task, index)
        with redirect_stdout(io.StringIO()), self.assertRaisesRegex(RuntimeError, "Incomplete"):
            compare([Timings(100), Incomplete(100)], SAMPLES, warmups=WARMUPS)


if __name__ == "__main__":
    unittest.main()
