"""Moka contributor commands. All builds run on isolated Git snapshots."""

import fcntl
import hashlib
import json
import os
import platform
import re
import signal
import subprocess
import sys
import time
from pathlib import Path
from tempfile import TemporaryDirectory

import evidence
import policy
from evidence import ROOT

sys.path.insert(0, str(ROOT / "project/release"))
import check

ARCH = {"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64"}[platform.machine()]
TARGET = f"{sys.platform}_{ARCH}"
CACHE = Path.home() / ".moka/verification"


def git(*args, **kwargs):
    return subprocess.check_output(["git", *args], cwd=ROOT, **kwargs).decode().strip()


def staged():
    files = git("diff", "--cached", "--name-only", "--diff-filter=ACMR", "-z")
    for path in files.split("\0"):
        if not path.endswith((".go", ".sh", ".py")) and not path.startswith(".githooks/"):
            continue
        blob = subprocess.check_output(["git", "show", ":" + path])
        if path.endswith(".go"):
            formatted = subprocess.check_output(["gofmt"], input=blob)
            policy.require(formatted == blob, f"Format and re-stage {path} with gofmt")
        elif path.endswith(".py"):
            compile(blob, path, "exec")
        else:
            subprocess.run(["sh", "-n"], input=blob, check=True)


def snapshot(tmp, commit):
    # Never test a dirty working directory and report it as the pushed commit.
    env = dict(os.environ, GIT_INDEX_FILE=str(tmp / "index"))
    git("read-tree", commit or "HEAD", env=env)
    if not commit:
        git("add", "-A", "--", ".", env=env)
    tree = git("write-tree", env=env)
    source = tmp / "source"
    source.mkdir()
    git("checkout-index", "--all", f"--prefix={source}/", env=env)
    if not commit and tree == git("rev-parse", "HEAD^{tree}"):
        commit = git("rev-parse", "HEAD")
    return tree, commit, source


def latest_release():
    return policy.stable(check.run("gh", "api", "repos/xgrimauu/moka/releases/latest", "--jq", ".tag_name"))


def tools(source, cache, rules, latest):
    match = re.search(r'^const temurinVersion = "([^"]+)"', (source / "cli/setup.go").read_text(), re.M)
    policy.require(match, "Could not identify the managed JDK pin")
    pin = match[1]
    bundle = Path.home() / f".moka/toolchains/temurin-{pin}-{sys.platform}-{ARCH}"
    if not bundle.exists():
        bootstrap = cache / "bootstrap"
        check.run("go", "build", "-C", "cli", "-o", bootstrap, ".", cwd=source)
        print(check.run(bootstrap, "setup", env=dict(os.environ, MOKA_JAVA_HOME="")))
    jdk = bundle / "Contents/Home" if sys.platform == "darwin" else bundle
    policy.require((jdk / "bin/javac").is_file(), f"Missing compiler at {jdk}; run moka setup")
    metadata = dict(platform=TARGET, jdk=pin, go=check.run("go", "version", cwd=source / "cli"), latest=latest,
                    jdk_release=hashlib.sha256((jdk / "release").read_bytes()).hexdigest(),
                    suite=evidence.suite(), samples=evidence.SAMPLES, warmups=evidence.WARMUPS)
    binaries = {tag: check.fetch_baseline(cache / tag, tag, TARGET)
                for tag in policy.baselines(rules, latest)}
    metadata["binaries"] = {tag: (path.parent / "binary.sha256").read_text()
                            for tag, path in binaries.items()}
    web = cache / check.WEB_COMMIT
    check.fetch_web(web)
    return metadata, jdk, bundle, binaries, web


def setup():
    existing = git("config", "--default", "", "--get", "core.hooksPath")
    policy.require(existing in ("", ".githooks"), "Existing Git hooks path; configure hooks manually")
    if not existing:
        hooks = Path(git("rev-parse", "--git-path", "hooks"))
        active = [p.name for p in hooks.glob("*") if p.is_file() and not p.name.endswith(".sample")
                  and os.access(p, os.X_OK)]
        policy.require(not active, f"Existing Git hooks: {active}; configure hooks manually")
    key = Path(os.environ.get("MOKA_SIGNING_KEY", CACHE / "signing")).expanduser().absolute()
    if not key.exists() and "MOKA_SIGNING_KEY" not in os.environ:
        print(f"Creating a dedicated local SSH signing key at {key}")
        subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-C", "moka-verification", "-f", key],
                       check=True)
    public = public_key(key)
    git("config", "--local", "extensions.worktreeConfig", "true")
    git("config", "--worktree", "moka.signingKey", str(key))
    git("config", "--worktree", "core.hooksPath", ".githooks")
    print("Hooks installed for this worktree. Public signer for maintainer review:")
    print(public)


def public_key(key):
    public = key if key.suffix == ".pub" else Path(str(key) + ".pub")
    policy.require(key.is_file() and public.is_file(), "Set MOKA_SIGNING_KEY to an SSH key with a public key")
    line = public.read_text().strip()
    policy.require(line.startswith("ssh-ed25519 ") and "\n" not in line, "Expected one Ed25519 public key")
    return "moka " + " ".join(line.split()[:2])


def execute(source, tmp, jdk, bundle, binaries, web, rules, latest, perf_only):
    env = dict(os.environ, MOKA_JAVA_HOME=str(jdk), JAVA_HOME=str(jdk), MOKA_CACHE_DIR=str(tmp / "cache"))
    env["PATH"] = f"{jdk}/bin:{env['PATH']}"
    # Rebuild the worker from the exact sources, even when checkout mtimes match.
    (source / "cli/worker/moka-worker.jar").unlink(missing_ok=True)
    if perf_only:
        check.run("make", "worker", cwd=source, env=env)
    else:
        try:
            subprocess.run(["make", "test"], cwd=source, env=env, check=True)
            subprocess.run(["make", "test-verification"], cwd=source, check=True)
        finally:
            if (source / "cli/moka").exists():
                check.run(source / "cli/moka", "daemon", "stop", env=env)
    version = re.search(r'^var mokaVersion = "([^"]+)"', (source / "cli/main.go").read_text(), re.M)[1]
    check.run("sh", "project/release/package.sh", version, f"{sys.platform}/{ARCH}", cwd=source, env=env)
    home = tmp / "installer"
    home.mkdir()
    toolchains = tmp / "toolchains"
    toolchains.mkdir()
    (toolchains / bundle.name).symlink_to(bundle)
    candidate, managed = check.smoke(home, binaries[latest], version, None, TARGET,
                                     source=source, toolchains=toolchains)
    return check.benchmark(candidate, home, managed, web, binaries, TARGET, rules,
                           samples=evidence.SAMPLES, warmups=evidence.WARMUPS)


def verify(mode, latest, commit=None):
    start = time.monotonic()
    cache = CACHE / TARGET
    cache.mkdir(parents=True, exist_ok=True)
    rules = policy.load()
    with TemporaryDirectory() as work:
        tmp = Path(work)
        tree, commit, source = snapshot(tmp, commit)
        policy.require(evidence.suite(source) == evidence.suite(),
                       "Verification tooling differs from the snapshot; check out the matching version")
        metadata, jdk, bundle, binaries, web = tools(source, cache, rules, latest)
        if mode == "setup":
            setup()
            return
        receipt = cache / f"{tree}.json"
        if mode == "perf":
            # A fresh failed measurement must not leave a previous pass reusable.
            receipt.unlink(missing_ok=True)
            execute(source, tmp, jdk, bundle, binaries, web, rules, latest, True)
            return
        configured = git("config", "--default", "", "--get", "moka.signingKey")
        policy.require(configured, "Run make setup in this worktree before verifying")
        key = Path(configured)
        signers = public_key(key)
        report = None
        if receipt.exists():
            try:
                raw = receipt.read_bytes()
                old_commit = json.loads(raw)["report"]["commit"]
                cached = evidence.verify(raw, signers, tree=tree, commit=old_commit,
                                         latest=latest, rules=rules)
                if all(cached[k] == v for k, v in metadata.items()):
                    report = cached
                    print(f"Reusing verified tree {tree[:12]}")
                    if commit == old_commit:
                        return raw
            except (ValueError, KeyError, TypeError, subprocess.CalledProcessError) as error:
                print(f"Refreshing verification: {error}")
        if not report:
            receipt.unlink(missing_ok=True)
            results = execute(source, tmp, jdk, bundle, binaries, web, rules, latest, False)
            report = dict(metadata, tree=tree, time=int(time.time()), results=results,
                          tests=["correctness", "installer"])
        report["commit"] = commit
        raw = evidence.sign(report, key)
        evidence.verify(raw, signers, tree=tree, commit=commit, latest=latest, rules=rules)
        staged_receipt = receipt.with_suffix(".tmp")
        staged_receipt.write_bytes(raw)
        staged_receipt.replace(receipt)
        print(f"Signed {tree[:12]} in {time.monotonic()-start:.1f}s")
        return raw


def publish_notes(remote, reports):
    # Push only receipts, ahead of the branch update. Concurrent writers cannot
    # overwrite one another: a non-fast-forward rejection triggers cloud checks.
    ref = f"refs/notes/moka-staging-{os.getpid()}"
    try:
        if git("ls-remote", remote, evidence.NOTES):
            git("fetch", "--no-tags", "--no-write-fetch-head", remote, f"{evidence.NOTES}:{ref}")
        for commit, raw in reports.items():
            git("notes", f"--ref={ref}", "add", "-f", "-F", "-", commit, input=raw)
        git("push", remote, f"{ref}:{evidence.NOTES}")
    except subprocess.CalledProcessError:
        print("Could not publish verification notes; GitHub will run the full checks.", file=sys.stderr)
    finally:
        git("update-ref", "-d", ref)


def main():
    mode = sys.argv[1]
    if mode == "staged":
        return staged()
    # Hook-local Git variables must not redirect commands in isolated fixtures.
    for var in git("rev-parse", "--local-env-vars").splitlines():
        os.environ.pop(var, None)
    if mode == "push":
        refs = [line.split() for line in sys.stdin]
        commits = {git("rev-parse", oid + "^{commit}") for _, oid, ref, _ in refs
                   if ref != evidence.NOTES and oid.strip("0")}
        if not commits:
            return
    CACHE.mkdir(mode=0o700, parents=True, exist_ok=True)
    signal.signal(signal.SIGALRM, check.expired)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with (CACHE / "lock").open("w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        latest = latest_release()
        if mode == "push":
            reports = {commit: verify(mode, latest, commit) for commit in commits}
            if sys.argv[2] == "origin":
                publish_notes(sys.argv[2], reports)
        else:
            verify(mode, latest)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, RuntimeError, OSError, subprocess.CalledProcessError) as error:
        sys.exit(f"Verification failed: {error}")
