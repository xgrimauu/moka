"""Sign successful checks locally; verify receipts with trusted OpenSSH public keys."""

import hashlib
import json
import os
import subprocess
import sys
import time
from pathlib import Path

import policy
import signatures

ROOT = Path(__file__).resolve().parents[2]
NAMESPACE = "moka-verification-v1"
NOTES = "refs/notes/moka-verification"
SAMPLES = 12
WARMUPS = 4
MAX_AGE = 24 * 3600


def suite(root=ROOT):
    digest = hashlib.sha256()
    files = [root / "Makefile", root / "project/onboarding/speed.py"]
    for folder in (".githooks", ".github/workflows", "project/release", "project/verification"):
        files.extend(p for p in (root / folder).iterdir() if p.is_file() and p.suffix != ".md")
    for path in sorted(files):
        digest.update(str(path.relative_to(root)).encode() + b"\0")
        digest.update(hashlib.sha256(path.read_bytes()).digest())
    return digest.hexdigest()


def encode(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def sign(report, key):
    signature = subprocess.run(
        ["ssh-keygen", "-q", "-Y", "sign", "-n", NAMESPACE, "-f", key, "-"],
        input=encode(report), stdout=subprocess.PIPE, check=True,
    ).stdout.decode()
    return encode({"report": report, "signature": signature})


def verify(raw, signers, *, commit, tree, latest, rules):
    policy.require(len(raw) < 65536 and signers.strip(), "Missing trust or oversized note")
    envelope = json.loads(raw)
    report = envelope["report"]
    signatures.verify(encode(report), envelope["signature"], signers, "moka", NAMESPACE)
    policy.require(report["tree"] == tree and report["commit"] == commit, "Wrong Git snapshot")
    policy.require(report["suite"] == suite() and report["latest"] == latest, "Stale checks or release")
    policy.require(0 <= time.time() - report["time"] <= MAX_AGE, "Expired verification")
    policy.require(report["tests"] == ["correctness", "installer"] and
                   report["samples"] == SAMPLES and report["warmups"] == WARMUPS,
                   "Incomplete checks")
    policy.require(report["jdk"].startswith("25.") and report["go"] and report["jdk_release"],
                   "Missing toolchain information")
    policy.check_results(rules, report["platform"], latest, report["results"])
    return report


if __name__ == "__main__":
    # CI runs this copy from the base branch, without executing the contributor's code.
    head, tree, latest = sys.argv[1:]
    verify(sys.stdin.buffer.read(65536), os.environ["MOKA_VERIFICATION_SIGNERS"],
           commit=head, tree=tree, latest=latest, rules=policy.load())
    print(f"Trusted local verification: {head}")
