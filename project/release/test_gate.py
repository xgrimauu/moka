"""Use synthetic timings so a broken release gate fails CI deterministically."""

import io
import unittest
from contextlib import redirect_stdout

from check import SAMPLES, compare


class Timings:
    def __init__(self, edit_ms):
        self.edit_ms = edit_ms

    def sample(self, app, task, index):
        if task == "edit":
            # Deliberately slow warmups and one outlier must not affect the median.
            return {"edited": 10 if index <= 4 else self.edit_ms / 1000}
        return {f"{app} {task}": 0.1}


class GateTest(unittest.TestCase):
    def test_limit_is_inclusive(self):
        with redirect_stdout(io.StringIO()):
            self.assertEqual(compare([Timings(100), Timings(115)], SAMPLES), 0)

    def test_single_regression_blocks_release(self):
        with redirect_stdout(io.StringIO()) as output:
            self.assertEqual(compare([Timings(100), Timings(116)], SAMPLES), 1)
        self.assertIn("+16.00% FAIL", output.getvalue())

    def test_missing_measurements_block_release(self):
        class Incomplete(Timings):
            def sample(self, app, task, index):
                return {} if index == 5 else super().sample(app, task, index)
        with redirect_stdout(io.StringIO()), self.assertRaisesRegex(RuntimeError, "Incomplete"):
            compare([Timings(100), Incomplete(100)], SAMPLES)


if __name__ == "__main__":
    unittest.main()
