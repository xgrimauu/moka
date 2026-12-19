import json
import os
import subprocess
import time
import unittest
from contextlib import redirect_stdout
from datetime import datetime, timedelta, timezone
from io import StringIO
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

import evidence
import local
import policy


class VerificationTests(unittest.TestCase):
    def setUp(self):
        work = TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.tmp = Path(work.name)
        self.rules = {"reference": "v0.4.0", "maximum_regression": 15}
        self.latest = "v0.5.0"
        self.rows = {tag: {name: [100, 115] for name in policy.WORKFLOWS}
                     for tag in policy.baselines(self.rules, self.latest)}

    def test_baselines(self):
        policy.load()  # Validate the proposed file even when PR timing uses the base policy.
        self.assertEqual(policy.baselines(self.rules, "v0.4.0"), ["v0.4.0"])
        self.assertEqual(list(self.rows), ["v0.5.0", "v0.4.0"])
        policy.check_results(self.rules, local.TARGET, self.latest, self.rows)
        for tag in self.rows:
            row = self.rows[tag]["basic build"]
            for value in (115.01, float("nan"), -1):
                row[1] = value
                with self.assertRaises(ValueError):
                    policy.check_results(self.rules, local.TARGET, self.latest, self.rows)
            row[1] = 100
        del self.rows["v0.4.0"]
        with self.assertRaisesRegex(ValueError, "baselines"):
            policy.check_results(self.rules, local.TARGET, self.latest, self.rows)

    def test_snapshot_uses_the_outgoing_commit_and_preserves_index(self):
        repo = self.tmp / "repo"
        repo.mkdir()
        with patch.object(local, "ROOT", repo):
            local.git("init", "-q")
            source = repo / "source"
            source.write_text("committed")
            local.git("add", "source")
            local.git("-c", "user.name=Test", "-c", "user.email=test@example.com",
                      "-c", "commit.gpgsign=false", "commit", "-qm", "snapshot")
            head = local.git("rev-parse", "HEAD")
            source.write_text("staged")
            local.git("add", "source")
            source.write_text("working")
            (repo / "extra").write_text("new")
            for commit, value in ((None, "working"), (head, "committed")):
                work = self.tmp / value
                work.mkdir()
                tree, actual, checkout = local.snapshot(work, commit)
                self.assertEqual(actual, commit)
                self.assertEqual(tree == local.git("rev-parse", "HEAD^{tree}"), bool(commit))
                self.assertEqual((checkout / "source").read_text(), value)
                self.assertEqual((checkout / "extra").exists(), commit is None)
            self.assertEqual(local.git("show", ":source"), "staged")

    def test_exception_scope(self):
        tomorrow = datetime.now(timezone.utc).date() + timedelta(days=1)
        file = self.tmp / "policy.toml"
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
        with self.assertRaisesRegex(ValueError, "must sign"):
            policy.load(file)
        key = self.tmp / "reviewer"
        subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key], check=True)
        subprocess.run(["ssh-keygen", "-q", "-Y", "sign", "-f", key, "-n", "moka-performance-policy",
                        file], check=True)
        with patch.dict(os.environ, MOKA_POLICY_SIGNERS="test " + (self.tmp / "reviewer.pub").read_text()):
            rules = policy.load(file)
        scope = ["linux_arm64", "v0.4.0", "basic build"]
        with redirect_stdout(StringIO()) as output:
            self.assertTrue(policy.passes(rules, *scope, 10, 12))
        self.assertIn("EXCEPTION #1", output.getvalue())
        self.assertFalse(policy.passes(rules, *scope, 10, 12.1))
        self.assertFalse(policy.passes(rules, *scope, 5, 6.1))
        self.assertFalse(policy.passes(rules, *scope, 20, 24))
        for i, other in enumerate(["linux_amd64", self.latest, "web lint"]):
            changed = scope.copy()
            changed[i] = other
            self.assertFalse(policy.passes(rules, *changed, 10, 12))
        rules["exception"][0]["expires"] -= timedelta(days=1)
        self.assertFalse(policy.passes(rules, *scope, 10, 12))
        file.write_text(file.read_text().replace('approved_by = "test"', 'approved_by = ""'))
        with self.assertRaises(ValueError):
            policy.load(file)

    def test_signed_results(self):
        key = self.tmp / "signer"
        subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key], check=True)
        signer = local.public_key(key)
        expected = dict(commit="a"*40, tree="b"*40, latest=self.latest, rules=self.rules)
        report = dict(commit=expected["commit"], tree=expected["tree"], latest=self.latest,
                      tests=["correctness", "installer"], suite=evidence.suite(), time=int(time.time()),
                      jdk="25.0.5.1+2", jdk_release="test", go="go1.24", platform=local.TARGET,
                      samples=evidence.SAMPLES, warmups=evidence.WARMUPS, results=self.rows)
        raw = evidence.sign(report, key)
        self.assertEqual(evidence.verify(raw, signer, **expected), report)
        changed = json.loads(raw)
        changed["report"]["results"][self.latest]["web lint"] = [100, 100]
        with self.assertRaises(subprocess.CalledProcessError):
            evidence.verify(evidence.encode(changed), signer, **expected)
        for field in ("commit", "tree", "latest"):
            with self.assertRaises(ValueError):
                evidence.verify(raw, signer, **{**expected, field: "other"})
        with patch("evidence.time.time", return_value=report["time"] + evidence.MAX_AGE + 1):
            with self.assertRaisesRegex(ValueError, "Expired"):
                evidence.verify(raw, signer, **expected)
        with patch("evidence.suite", return_value="other"):
            with self.assertRaisesRegex(ValueError, "Stale"):
                evidence.verify(raw, signer, **expected)
        with self.assertRaises(ValueError):
            evidence.verify(raw, "", **expected)
        del report["results"][self.latest]["web lint"]
        with self.assertRaisesRegex(ValueError, "Incomplete"):
            evidence.verify(evidence.sign(report, key), signer, **expected)


if __name__ == "__main__":
    unittest.main()
