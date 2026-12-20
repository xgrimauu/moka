"""Use synthetic timings so a broken release gate fails CI deterministically."""

import hashlib
import io
import os
import subprocess
import unittest
from contextlib import ExitStack, redirect_stdout
from datetime import datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch
from zipfile import ZipFile

from check import SAMPLES, WARMUPS, Version, compare, policy


class Timings:
    def __init__(self, edit_ms):
        self.edit_ms = edit_ms

    def sample(self, app, task, index):
        if task == "edit":
            # Deliberately slow warmups and one outlier must not affect the median.
            return {"edited": 10 if index <= WARMUPS else self.edit_ms / 1000}
        return {f"{app} {task}": 0.1}


class GateTest(unittest.TestCase):
    def test_edit_rejects_stale_executable_jar(self):
        with TemporaryDirectory() as work, ExitStack() as cleanup:
            root = Path(work)
            web = root / "web"
            (web / "src/main").mkdir(parents=True)
            (web / "moka.toml").write_text('name = "web"\n')
            # Simulate a build that always packages the very first version.
            cli = root / "moka"
            cli.write_text('#!/bin/sh\nif [ "$1" = build ]; then cp ../../old.jar toy.jar; fi\n')
            cli.chmod(0o755)
            version = Version(root / "bench", cli, web, None, cleanup)
            home = os.environ.get("MOKA_JAVA_HOME") or os.environ.get("JAVA_HOME")
            javac = Path(home) / "bin/javac" if home else "javac"
            subprocess.run([javac, "-d", root, version.root / "basic/src/main/Main.java"], check=True)
            with ZipFile(root / "old.jar", "w") as jar:
                jar.writestr("META-INF/MANIFEST.MF", "Manifest-Version: 1.0\nMain-Class: Main\n\n")
                jar.write(root / "Main.class", "Main.class")
            with self.assertRaisesRegex(RuntimeError, "expected 1007"):
                version.sample("basic", "edit", 7)

    def test_baselines(self):
        policy.load()  # Check the proposed configuration even when timing uses the base policy.
        rules = {"reference": "v0.4.0", "maximum_regression": 15}
        self.assertEqual(policy.baselines(rules, "v0.4.0"), ["v0.4.0"])
        self.assertEqual(policy.baselines(rules, "v0.5.0"), ["v0.5.0", "v0.4.0"])
        for tag in policy.baselines(rules, "v0.5.0"):
            scope = (rules, "linux_amd64", tag, "basic build")
            self.assertTrue(policy.passes(*scope, 100, 115))
            self.assertFalse(policy.passes(*scope, 100, 115.01))
            for value in (float("nan"), -1, 0):
                with self.assertRaises(ValueError):
                    policy.passes(*scope, 100, value)

    def test_policy_approval_and_scope(self):
        tomorrow = datetime.now(timezone.utc).date() + timedelta(days=1)
        with TemporaryDirectory() as work:
            file = Path(work) / "policy.toml"
            file.write_text(f'''reference = "v0.4.0"
maximum_regression = 15
[[exception]]
workflow = "basic build"
platform = "linux_arm64"
baseline = "v0.4.0"
maximum_regression = 20
maximum_overhead_ms = 2
reason = "Test case"
issue = 1
approved_by = "test"
expires = {tomorrow}
''')
            with patch.dict(os.environ, MOKA_APPROVED_POLICY_SHA256=""):
                with self.assertRaisesRegex(ValueError, "must approve"):
                    policy.load(file)
            digest = hashlib.sha256(file.read_bytes()).hexdigest()
            with patch.dict(os.environ, MOKA_APPROVED_POLICY_SHA256=digest):
                rules = policy.load(file)
                file.write_text(file.read_text().replace("= 20\n", "= 25\n"))
                with self.assertRaisesRegex(ValueError, "must approve"):
                    policy.load(file)
        scope = ["linux_arm64", "v0.4.0", "basic build"]
        with redirect_stdout(io.StringIO()) as output:
            self.assertTrue(policy.passes(rules, *scope, 10, 12))
        self.assertIn("EXCEPTION #1", output.getvalue())
        self.assertFalse(policy.passes(rules, *scope, 5, 6.1))
        self.assertFalse(policy.passes(rules, *scope, 20, 24))
        for i, other in enumerate(["linux_amd64", "v0.5.0", "web lint"]):
            changed = scope.copy()
            changed[i] = other
            self.assertFalse(policy.passes(rules, *changed, 10, 12))
        rules["exception"][0]["expires"] -= timedelta(days=1)
        self.assertFalse(policy.passes(rules, *scope, 10, 12))

    def test_reference_and_default_limit_are_protected(self):
        with TemporaryDirectory() as work, patch.dict(os.environ, MOKA_APPROVED_POLICY_SHA256=""):
            file = Path(work) / "policy.toml"
            file.write_text('reference = "v0.5.0"\nmaximum_regression = 15\napproved_by = "test"\n')
            with self.assertRaisesRegex(ValueError, "must approve"):
                policy.load(file)
            file.write_text('reference = "v0.4.0"\nmaximum_regression = 16\n')
            with self.assertRaisesRegex(ValueError, "at most 15%"):
                policy.load(file)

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
