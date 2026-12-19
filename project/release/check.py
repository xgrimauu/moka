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
from speed import Version, compare, expired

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
    name = f"moka_{tag[1:]}_{target}.tar.gz"
    url = f"{REPO}/releases/download/{tag}"
    curl = ("curl", "-fsSL", "--retry", "3")
    checksums = run(*curl, f"{url}/checksums.txt")
    archive = home / name
    run(*curl, f"{url}/{name}", "-o", archive)
    digest = hashlib.sha256(archive.read_bytes()).hexdigest()
    require(f"{digest}  {name}" in checksums.splitlines(), f"Bad baseline checksum: {name}")
    run("tar", "-xzf", archive, "-C", home, "moka")
    return home / "moka"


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


def smoke(home, baseline, version, java21, target):
    tools = installer_path(home)
    env = dict(HOME=str(home), PATH=tools, MOKA_VERSION="v" + version,
               ASSETS=str(ROOT / "dist"), TMPDIR=str(home))
    installer = ("sh", ROOT / "install.sh")
    cli = home / ".local/bin/moka"
    cli.parent.mkdir(parents=True)
    shutil.copy2(baseline, cli)
    archive = ROOT / f"dist/moka_{version}_{target}.tar.gz"
    # Neither a damaged download nor failed JDK setup may replace the old CLI.
    damaged = home / "damaged"
    damaged.mkdir()
    (damaged / archive.name).write_bytes(b"truncated")
    shutil.copyfile(archive.parent / "checksums.txt", damaged / "checksums.txt")
    run(*installer, env=dict(env, ASSETS=str(damaged)), code=1, expect="SHA-256 mismatch")
    require(cli.read_bytes() == baseline.read_bytes(), "Bad checksum replaced the old CLI")
    run(*installer, env=dict(env, MOKA_JAVA_HOME=str(java21)), code=1, expect="JDK 25 required")
    require(cli.read_bytes() == baseline.read_bytes(), "Failed upgrade replaced the old CLI")
    require(not (home / ".moka/toolchains").exists(), "Override provisioned a JDK")

    start = perf_counter()
    output = run(*installer, env=env, expect=f"Installed moka {version} (jdk 25")
    require("managed)" in output, output)
    print(f"Installed {target}: {archive.stat().st_size} CLI bytes; setup {perf_counter()-start:.2f}s")
    managed = java_home(home)
    inode = managed.stat().st_ino
    offline = dict(env, HTTPS_PROXY="http://127.0.0.1:1")
    for major, jdk in ((21, java21), (25, managed)):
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
    print("PASS: checksum, upgrade rollback, no system Java, Java 21/25, override, offline, source, javac, JAR, clean")
    return cli, managed


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("version", help="candidate version without the v prefix")
    parser.add_argument("baseline", help="latest published stable tag")
    parser.add_argument("java21", type=Path, help="JDK 21 for installer compatibility tests")
    parser.add_argument("--target", help="expected OS and architecture on this runner")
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
    with TemporaryDirectory(prefix="moka-release-") as tmp, ExitStack() as cleanup:
        root = Path(tmp)
        old, new, web = root / "base", root / "next", root / "web"
        old.mkdir()
        new.mkdir()
        baseline = fetch_baseline(old, args.baseline, target)
        candidate, jdk = smoke(new, baseline, args.version, args.java21, target)
        run("git", "clone", "--depth=1", "--branch=v0.3.0", REPO + "-web.git", web)
        require(run("git", "-C", web, "rev-parse", "HEAD") == WEB_COMMIT, "Unexpected moka-web revision")
        # v0.4.0 predates setup. Compare it on the candidate JDK. Later releases
        # use their own managed JDK so a JDK upgrade is included in the gate.
        env = dict(PATH=os.environ["PATH"], HOME=str(old))
        if args.baseline == "v0.4.0":
            env["MOKA_JAVA_HOME"] = str(jdk)
        else:
            run(baseline, "setup", env=env)
            env["JAVA_HOME"] = str(java_home(old))
        print(run(baseline, "version", env=env, expect=f"moka {args.baseline[1:]} (jdk 25"))
        print(run(candidate, "version", env=dict(PATH=env["PATH"], HOME=str(new))))
        base = Version(old, baseline, web, None, cleanup, env=env)
        # The HTTP samples launch the packaged JAR via JAVA_HOME.
        current = Version(new, candidate, web, None, cleanup,
                          env=dict(PATH=env["PATH"], JAVA_HOME=str(jdk)))
        return compare([base, current], SAMPLES, warmups=WARMUPS, show_spread=True)


if __name__ == "__main__":
    raise SystemExit(main())
