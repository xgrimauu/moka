# Managed JDK prototype

The installer runs `moka setup` before replacing the CLI. Setup downloads Temurin
25.0.5.1+2 for the current OS and architecture, verifies the pinned SHA-256,
extracts to a temporary directory, checks the release and launchers, and renames
the image into `~/.moka/toolchains`. The only opt-out is `MOKA_JAVA_HOME`, which
must point to JDK 25 on each invocation. Normal commands read local JDK metadata.

## Installation

On Apple Silicon, the CLI archive was 2,887,163 bytes. The JDK added 136,452,381
bytes to the first download and occupied 294 MiB after extraction. The shell
installer took 3.80 seconds with the CLI archive and checksum served from local
files and the JDK downloaded from GitHub. Repeat installs took 0.28 and 0.30
seconds with network access to the JDK blocked. These times exclude fetching
the CLI and resolving the release tag. The JDK download alone needs at least
10.9 seconds on a 100 Mbps connection.

Tested setup, offline validation, project creation, source execution, packaging,
and `moka run hello.jar` on macOS and Linux, ARM64 and x86-64. The x86-64 tests
used emulation on an ARM64 Mac. Both Linux containers started without Java.
Linux ARM64 emitted a JVM warning about unavailable SVE support but ran the
programs successfully. On macOS, the prototype also worked with an empty `PATH`
after setup, including `--no-daemon` compilation. `moka clean --all` kept the JDK.

With `JAVA_HOME` pointing at 21 or 25, the CLI kept using the managed JDK.
An explicit JDK 25 override skipped provisioning. A JDK 21 override failed
before the installer replaced the previously installed v0.4.0 binary.
The Go tests include corrupt downloads, failed launchers and incorrect versions.

## Daily workflows

Apple Silicon, median milliseconds, four warmup pairs followed by 18 alternating
pairs per workflow. Baseline: released v0.4.0 with local OpenJDK 25.0.2.
Candidate: release-style prototype with managed Temurin 25.0.5.1+2. Both used
the same moka-web sources and built-in record codec. The comparison includes
the change in JDK distribution and patch level. Each row must stay within 15%
of its baseline. HTTP samples start packaged JARs directly on each side's JVM.

| Workflow | Baseline | Managed | Change |
|---|---:|---:|---:|
| New project | 3.914 | 4.091 | +4.55% |
| Basic cached build | 5.039 | 5.418 | +7.52% |
| Basic test | 29.290 | 29.548 | +0.88% |
| Basic edited build | 16.919 | 17.657 | +4.36% |
| Web cached build | 6.567 | 6.582 | +0.23% |
| Web fresh build | 88.290 | 95.580 | +8.26% |
| Web lint | 17.331 | 18.579 | +7.20% |
| Web test | 41.096 | 41.369 | +0.67% |
| Web JAR to first GET | 89.661 | 92.050 | +2.66% |
| JSON cached build | 5.554 | 5.566 | +0.23% |
| JSON fresh build | 75.402 | 77.392 | +2.64% |
| JSON test | 46.854 | 47.667 | +1.74% |
| JSON JAR to first POST | 101.342 | 102.472 | +1.11% |
| JSON warm POST | 0.240 | 0.242 | +0.96% |

To reproduce, build the candidate, run its setup with `MOKA_JAVA_HOME` unset,
and use the managed JDK directory printed by setup:

```sh
python3 -B project/managed-jdk/speed.py \
  /path/to/moka-0.4.0 /path/to/baseline-jdk-25 \
  ./cli/moka /path/to/managed-jdk-home ../moka-web
```

## Gradle comparison

Ran `moka run bench --gson` separately, with the managed JDK also supplied to
Gradle through `JAVA_HOME`. The suite verified identical JSON from `moka run`,
the executable JAR, and `gradle run`. The median edited build took 28.4 ms
for Moka's fat JAR and 334.2 ms for Gradle's thin JAR with configuration
caching. The corresponding cached builds took 7.5 and 303.9 ms (five samples).

## Remaining release decisions

Changing the pinned JDK version creates a new installation. The prototype
leaves old versions in place for other CLI binaries. Before release, decide
how to retire unused toolchains and publish JDK security updates.
