# Release checks

The [GitHub Actions workflow](../../.github/workflows/release.yml) runs on pull
requests, pushes to `main`, `v*` tags, and manual dispatch. Only a tag push can
publish. Tags use `vMAJOR.MINOR.PATCH`, optionally with a prerelease suffix.

For an up-to-date, same-repository pull request, GitHub uses the base branch
verifier to check a signed Git note for the exact head commit and tree. The
signature must be from an enrolled workstation, less than 24 hours old, and
cover the current suite, baselines, installation, correctness and all timings.
See [contributor setup](../../CONTRIBUTING.md#trust-and-performance).

Missing or invalid evidence, changes to verification infrastructure, and
branches behind the base trigger full checks. Pushes to `main`, manual runs and
release tags always run the full suite:

1. Rebuild the worker and run `make test` with an explicit JDK 25 and again with
   the managed JDK. Verify the Gson application with `moka run bench --gson`.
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
baseline on any target, publication stops unless a signed exception applies.
There is no averaging across
platforms or workflows. The 14 measurements cover scaffolding, cached builds,
edited and fresh builds, lint, tests, first HTTP GET and JSON POST, and warm
JSON POST. Installation times are reported separately because they depend on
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
level for that change. A human maintainer reviews the whole file and signs it
with a separate Ed25519 policy key:

```sh
ssh-keygen -Y sign -f /path/to/policy-key -n moka-performance-policy project/verification/performance.toml
```

Commit `performance.toml.sig` alongside the policy. Configure `MOKA_POLICY_SIGNERS`
in GitHub Actions repository variables and the local environment with the public
key in OpenSSH allowed-signers format (`maintainer-name ssh-ed25519 …`).
Use the same approver name for the entire file. Workstation enrollment alone
grants no policy authority. Pull requests are tested against the base policy;
land an approved policy change separately before a change that needs it.

## Local reproduction

For day-to-day work, `make verify` reuses the managed JDK and tests the host
archive. It runs four warmup pairs followed by 60 measured pairs for scaffolding
and cached builds and 12 for other workflows. `make perf` runs just the
installation and timing checks. Run `make test-verification` to test the
gate, policy and signatures without downloading anything.

To reproduce the release checks, use Go 1.24+, Python 3.11+, OpenSSH, Git, authenticated `gh`,
`curl`, `tar`, and a JDK 21 for the compatibility test. The command uses
`JAVA_HOME` for that JDK unless you supply `JAVA21_HOME`. To rebuild the Java
worker from source, supply a JDK 25 through `MOKA_JAVA_HOME` or `PATH`.

```sh
make release-check JAVA21_HOME=/path/to/jdk-21
```

This builds the four archives under `dist/` and runs the installer and
performance checks on the host platform. It leaves the installed CLI and
system Java alone.
