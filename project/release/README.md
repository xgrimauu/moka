# Release checks

The [GitHub Actions workflow](../../.github/workflows/release.yml) runs on pull
requests, pushes to `dev` and `main`, `v*` tags, and manual dispatch. Only a tag push can
publish. Tags use `vMAJOR.MINOR.PATCH`, optionally with a prerelease suffix.

## Release flow

1. Develop on `dev`. When the release is ready, open a release PR from `dev`
   to `main`. Review the changes since the last release and wait for CI.
2. Merge the release PR and wait for the `main` checks to pass. Push the
   version tag on that exact commit. The workflow rejects a release tag
   unless it points to the tip of `main` when the build starts.
3. The tag starts a fresh run. GitHub publishes its tested archives only
   after all four platforms pass. Merge `main` back into `dev` to keep the
   branches in sync, especially after a squash merge.

For an urgent patch, branch from `main`, open a patch release PR to `main`
and follow the same checks, tagging and merge back into `dev`. This keeps
unfinished work out of the patch.

## Checks

Every run executes the full suite in GitHub Actions:

1. Rebuild the worker and run `make test` with an explicit JDK 25 and again with
   the managed JDK. Check test selection, timings and parallel reporting with
   JUnit Jupiter using `python3 -B project/verification/test_junit.py` (requires
   Maven Central). Verify the Gson application with `moka run bench --gson`.
   Gradle timings are for context. The regression baseline is Moka.
2. Package all four binaries once. On macOS and Linux, each on ARM64 and x86-64,
   install the matching archive in a temporary home. The installer reads the
   candidate archive and checksums from the build artifact. It downloads the
   real JDK. Check failed-upgrade rollback, installation without Java on `PATH`,
   system JDK 21 and 25, explicit overrides, offline reuse, running source,
   direct `javac`, executable JARs and `clean --all`.
3. On each runner, compare against the **latest stable GitHub release**, resolved
   once for the run, and the **long-term reference** in
   [performance.toml](../verification/performance.toml). When both are v0.4.0,
   one comparison covers both. Verify each archive checksum and use the same pinned
   `moka-web` v0.3.0 sources for both sides. v0.4.0 uses the candidate's JDK
   because it predates managed setup. Subsequent releases use their own pinned
   JDKs, so upgrading Java is part of the comparison.
4. Publish the exact tested archives only after every job succeeds. Recheck
   checksums and the baseline before publishing. A missing baseline, broken
   installation, failed benchmark or changed stable release blocks publication.
   Existing releases are never overwritten.

## What blocks a release?

The [benchmark](../onboarding/speed.py) runs each side serially, alternating
which goes first. It discards ten warmup pairs and compares medians across
60 measured pairs. Each row also reports the middle 50% of timings so you can
see how much they vary on the runner. If **any** candidate median exceeds **1.15 times** its own
baseline on any target, publication stops unless an approved exception applies.
There is no averaging across
platforms or workflows. The 14 measurements cover scaffolding, cached builds,
edited and fresh builds, lint, tests, first HTTP GET and JSON POST, and warm
JSON POST. After every timed edit build, the benchmark runs the resulting JAR
and checks the value from that exact edit. This validation is outside the timer.
Installation times are reported separately because they depend on
network throughput.

Read each job summary or download `results-*` from the run. Rows marked `FAIL`
identify the affected workflows. Investigate host load and changes to Moka or
the JDK. Fix or revert a regression and tag the corrected commit. If a new
stable version was published during checks, rerun the entire workflow to
refresh the baseline. A failed workflow leaves the Git tag in place.

## Policy approval

The default limit cannot exceed 15%. A maintainer can approve a temporary
exception for one workflow, platform and baseline. Record the reason, an issue
with measurements, maximum percentage and absolute overhead in milliseconds,
approver and expiry date using the commented example in the policy. Both caps
apply. The exception stops applying at 00:00 UTC on the expiry date.

Changing the reference also requires approval. Set `approved_by` at the top
level for that change. A human maintainer reviews the whole file and records
its SHA-256 digest in the GitHub Actions repository variable
`MOKA_APPROVED_POLICY_SHA256`. The default policy needs no variable.

```sh
shasum -a 256 project/verification/performance.toml
```

CI validates the proposed policy but measures pull requests against the base
branch policy. Land any policy change separately. When replacing an existing
approval, list both digests on separate lines until the change lands, then
remove the old digest. An approved policy still requires all benchmarks to run.

## Local reproduction

Run `make test-gate` to test the gate without downloading anything. If the
policy requires approval, export the same digest as in GitHub Actions.

To reproduce the release checks, use Go 1.24+, Python 3.11+, Git, authenticated `gh`,
`curl`, `tar`, and a JDK 21 for the compatibility test. The command uses
`JAVA_HOME` for that JDK unless you supply `JAVA21_HOME`. To rebuild the Java
worker from source, supply a JDK 25 through `MOKA_JAVA_HOME` or `PATH`.

```sh
make release-check JAVA21_HOME=/path/to/jdk-21
```

This builds the four archives under `dist/` and runs the installer and
performance checks on the host platform. It leaves the installed CLI and
system Java alone.
