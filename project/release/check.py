"""Exercise the actual release archive and compare it with a published release."""

import argparse
import hashlib
import os
import platform
import re
import shutil
import signal
import subprocess
import sys
from contextlib import ExitStack
from pathlib import Path
from tempfile import TemporaryDirectory
from time import perf_counter

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "project/onboarding"))
sys.path.insert(0, str(ROOT / "project/verification"))
from speed import Version, compare, expired
import policy

WEB_COMMIT = "7a81b5338e69454ed932471a07f91732f17eefea"  # moka-web v0.3.0
REPO = "https://github.com/xgrimauu/moka"
SAMPLES = 60
WARMUPS = 10


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def run(*args, env=None, cwd=None, expect="", code=0):
    result = subprocess.run(args, cwd=cwd, env=env, text=True, timeout=300,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    require(result.returncode == code and expect in result.stdout,
            f"{args} returned {result.returncode}, expected {code} and {expect!r}:\n{result.stdout}")
    return result.stdout.strip()


def fetch_baseline(home, tag, target):
    home.mkdir(parents=True, exist_ok=True)
    binary = home / "moka"
    checksum = home / "binary.sha256"
    if binary.is_file() and checksum.is_file():
        require(hashlib.sha256(binary.read_bytes()).hexdigest() == checksum.read_text(),
                f"Corrupt cached baseline; remove {home}")
        return binary
    name = f"moka_{tag[1:]}_{target}.tar.gz"
    url = f"{REPO}/releases/download/{tag}"
    curl = ("curl", "-fsSL", "--retry", "3")
    checksums = run(*curl, f"{url}/checksums.txt")
    archive = home / name
    run(*curl, f"{url}/{name}", "-o", archive)
    digest = hashlib.sha256(archive.read_bytes()).hexdigest()
    require(f"{digest}  {name}" in checksums.splitlines(), f"Bad baseline checksum: {name}")
    run("tar", "-xzf", archive, "-C", home, "moka")
    checksum.write_text(hashlib.sha256(binary.read_bytes()).hexdigest())
    return binary


def fetch_web(web):
    if not web.exists():
        run("git", "clone", "--depth=1", "--branch=v0.3.0", REPO + "-web.git", web)
    require(run("git", "-C", web, "rev-parse", "HEAD") == WEB_COMMIT and
            not run("git", "-C", web, "status", "--porcelain", "--untracked-files=all", "--ignored"),
            f"Unexpected moka-web revision or local changes in {web}")


def java_home(home):
    # Each isolated home must contain exactly one managed JDK.
    jdk, = (home / ".moka/toolchains").glob("temurin-*")
    return jdk / "Contents/Home" if sys.platform == "darwin" else jdk


def installer_path(home):
    # Only the unpublished CLI assets are local. Setup downloads the real JDK.
    tools = home / "tools"
    tools.mkdir()
    for name in "sh tar gzip uname awk mktemp install rm mkdir mv cp sha256sum shasum perl".split():
        path = shutil.which(name)
        if path:
            (tools / name).symlink_to(path)
    curl = tools / "curl"
    curl.write_text("""#!/bin/sh
set -eu
case "$2" in
    "https://github.com/xgrimauu/moka/releases/download/$MOKA_VERSION/"*)
        cp "$ASSETS/${2##*/}" "$4" ;;
    *) exit 99 ;;
esac
""")
    curl.chmod(0o755)
    return str(tools)


def smoke(home, baseline, version, java21, target, *, source=ROOT, toolchains=None):
    tools = installer_path(home)
    env = dict(HOME=str(home), PATH=tools, MOKA_VERSION="v" + version,
               ASSETS=str(source / "dist"), TMPDIR=str(home))
    installer = ("sh", source / "install.sh")
    cli = home / ".local/bin/moka"
    cli.parent.mkdir(parents=True)
    shutil.copy2(baseline, cli)
    archive = source / f"dist/moka_{version}_{target}.tar.gz"
    # Neither a damaged download nor failed JDK setup may replace the old CLI.
    damaged = home / "damaged"
    damaged.mkdir()
    (damaged / archive.name).write_bytes(b"truncated")
    shutil.copyfile(archive.parent / "checksums.txt", damaged / "checksums.txt")
    run(*installer, env=dict(env, ASSETS=str(damaged)), code=1, expect="SHA-256 mismatch")
    require(cli.read_bytes() == baseline.read_bytes(), "Bad checksum replaced the old CLI")
    run(*installer, env=dict(env, MOKA_JAVA_HOME=str(java21 or damaged)), code=1, expect="JDK 25 required")
    require(cli.read_bytes() == baseline.read_bytes(), "Failed upgrade replaced the old CLI")
    require(not (home / ".moka/toolchains").exists(), "Override provisioned a JDK")

    if toolchains:
        # Local iteration reuses the already provisioned distribution.
        (home / ".moka").mkdir(exist_ok=True)
        (home / ".moka/toolchains").symlink_to(toolchains)
    start = perf_counter()
    output = run(*installer, env=env, expect=f"Installed moka {version} (jdk 25")
    require("managed)" in output, output)
    print(f"Installed {target}: {archive.stat().st_size} CLI bytes; setup {perf_counter()-start:.2f}s")
    managed = java_home(home)
    inode = managed.stat().st_ino
    offline = dict(env, HTTPS_PROXY="http://127.0.0.1:1")
    for major, jdk in ((21, java21), (25, managed)):
        if not jdk:
            continue
        system = dict(offline, JAVA_HOME=str(jdk), PATH=f"{jdk}/bin:{tools}")
        start = perf_counter()
        run(*installer, env=system, expect=f"{managed}, managed)")
        require(managed.stat().st_ino == inode, "Reinstall replaced the JDK")
        print(f"Reinstall with system JDK {major}: {perf_counter()-start:.2f}s")

    other = home / "override"
    other.mkdir()
    override = dict(offline, HOME=str(other), MOKA_JAVA_HOME=str(managed))
    run(*installer, env=override, expect="MOKA_JAVA_HOME)")
    require(not (other / ".moka/toolchains").exists(), "Explicit JDK triggered a download")
    missing = dict(offline, HOME=str(other), JAVA_HOME=str(managed))
    run(cli, "setup", "--offline", env=missing, code=1, expect="online")
    run(cli, "build", env=missing, cwd=other, code=1, expect="moka setup")

    def moka(*args, **kwargs):
        return run(cli, *args, cwd=home, env=offline, **kwargs)

    moka("setup", "--offline", expect="managed)")
    moka("new", "demo")
    try:
        moka("run", "demo", expect="Hello from demo!")
        moka("build", "--no-cache", "--no-daemon", "-o", "demo.jar", "demo")
        moka("run", "demo.jar", expect="Hello from demo!")
    finally:
        moka("daemon", "stop")
    moka("clean", "--all")
    moka("setup", "--offline", expect="managed)")
    print("PASS: checksum, upgrade rollback, no system Java, override, offline, source, javac, JAR, clean")
    return cli, managed


def benchmark(candidate, home, jdk, web, binaries, target, rules, *, samples=SAMPLES, warmups=WARMUPS):
    results = {}
    failed = False
    for tag, binary in binaries.items():
        print(f"Comparing {target} with {tag}")
        with TemporaryDirectory() as tmp, ExitStack() as cleanup:
            old, new = Path(tmp) / "base", Path(tmp) / "next"
            new.mkdir()
            (new / ".moka").symlink_to(home / ".moka")
            env = dict(PATH=os.environ["PATH"], HOME=str(binary.parent))
            if tag == "v0.4.0":
                env["MOKA_JAVA_HOME"] = str(jdk)
            else:
                run(binary, "setup", env=env)
                env["JAVA_HOME"] = str(java_home(binary.parent))
                old.mkdir()
                (old / ".moka").symlink_to(binary.parent / ".moka")
            print(run(binary, "version", env=env, expect=f"moka {tag[1:]} (jdk 25"))
            base = Version(old, binary, web, None, cleanup, env=env)
            current = Version(new, candidate, web, None, cleanup,
                              env=dict(PATH=env["PATH"], JAVA_HOME=str(jdk)))
            rows = results[tag] = {}

            def evaluate(label, before, after):
                rows[label] = [before, after]
                return policy.passes(rules, target, tag, label, before, after)

            failed |= bool(compare([base, current], samples, warmups=warmups,
                                   short_samples=SAMPLES, show_spread=True, evaluate=evaluate))
            require(set(rows) == policy.WORKFLOWS, f"Incomplete workflow results for {tag}")
    require(not failed, "Performance limit exceeded; see FAIL rows above")
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("version", help="candidate version without the v prefix")
    parser.add_argument("baseline", help="latest published stable tag")
    parser.add_argument("java21", type=Path, help="JDK 21 for installer compatibility tests")
    parser.add_argument("--target", help="expected OS and architecture on this runner")
    parser.add_argument("--policy", type=Path, default=policy.POLICY)
    args = parser.parse_args()
    require(re.fullmatch(r"\d+\.\d+\.\d+(-[a-zA-Z0-9.-]+)?", args.version), "Invalid candidate version")
    require(re.fullmatch(r"v\d+\.\d+\.\d+", args.baseline), "Expected a stable baseline tag")
    require(args.baseline != "v" + args.version, "Refusing to benchmark a release against itself")
    args.java21 = args.java21.resolve()
    require((args.java21 / "bin/java").is_file(), "Set JAVA21_HOME to a JDK 21 directory")
    run(args.java21 / "bin/java", "-version", expect='version "21')
    arch = {"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64"}[platform.machine()]
    target = f"{sys.platform}_{arch}"
    require(not args.target or args.target == target, f"Expected {args.target}, running on {target}")
    print(f"{target}: {args.baseline} -> v{args.version}, {SAMPLES} alternating pairs")
    signal.signal(signal.SIGALRM, expired)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    rules = policy.load(args.policy)
    with TemporaryDirectory(prefix="moka-release-") as tmp:
        root = Path(tmp)
        new, web = root / "next", root / "web"
        new.mkdir()
        binaries = {tag: fetch_baseline(root / tag, tag, target)
                    for tag in policy.baselines(rules, args.baseline)}
        candidate, jdk = smoke(new, binaries[args.baseline], args.version, args.java21, target)
        fetch_web(web)
        benchmark(candidate, new, jdk, web, binaries, target, rules)


if __name__ == "__main__":
    raise SystemExit(main())
