"""Compare v0.4.0 on an existing JDK 25 with the managed toolchain, serially."""

import argparse
import os
import signal
import sys
from contextlib import ExitStack
from pathlib import Path
from tempfile import TemporaryDirectory

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "onboarding"))
from speed import Version, compare, expired


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ("baseline", "baseline_jdk", "candidate", "managed_jdk", "web"):
        parser.add_argument(arg, type=Path)
    args = parser.parse_args()
    signal.signal(signal.SIGALRM, expired)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    home = Path.home()
    with TemporaryDirectory() as tmp, ExitStack() as cleanup:
        root = Path(tmp)
        os.environ["MOKA_JAVA_HOME"] = str(args.baseline_jdk.resolve(strict=True))
        base = Version(root / "a", args.baseline, args.web, None, cleanup)
        del os.environ["MOKA_JAVA_HOME"]
        # The HTTP samples launch the packaged JAR directly with JAVA_HOME.
        os.environ["JAVA_HOME"] = str(args.managed_jdk.resolve(strict=True))
        (root / "b").mkdir()
        (root / "b/.moka").symlink_to(home / ".moka")
        candidate = Version(root / "b", args.candidate, args.web, None, cleanup)
        return compare([base, candidate], 18)


if __name__ == "__main__":
    raise SystemExit(main())
