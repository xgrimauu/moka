# Contributing to Moka

Use this guide when changing Moka's CLI, compiler worker, installer, benchmarks, or release automation. If you're building a Java application or library with Moka, follow the [application guide](docs/agents.md).

## Start here

Read the [manifesto](MANIFESTO.md) and find the affected component in the [repository map](#repository-map). Keep the edit, build, and test loop fast for both people and agents.

From a trusted checkout on macOS or Linux, use Git, Make, Go 1.24+, Python 3.11+, OpenSSH with `ssh-keygen -Y`, `tar`, `curl` and authenticated `gh`. Run once per worktree:

```sh
make setup
```

This provisions the pinned JDK 25, caches release binaries and the web fixture, and installs `.githooks` for this worktree. Setup asks OpenSSH to create a dedicated local Ed25519 key under `~/.moka/verification/` unless you supply `MOKA_SIGNING_KEY` pointing at a key with a `.pub` file or an agent-backed `.pub` file. Use a passphrase. Share only the **public** signer line printed by setup with a maintainer. Setup cannot grant trust on GitHub.

For iterative development, use `make build` and `./cli/moka` to exercise this checkout. Rebuilding the worker requires `javac` and `jar` on `PATH` or a JDK 25 directory in `MOKA_JAVA_HOME`. `make verify` supplies these tools from the managed JDK. `make install` and `make link` both replace the user's installed command and are optional.

## Before submitting

1. Add a regression test for behavior changes. Run focused tests while iterating. `make test` runs Go vet, Go race tests, worker lint and worker tests. `make perf` exercises the packaged CLI and benchmarks. It clears the current tree's cached result and leaves signing to `make verify`.
2. Update CLI help and examples for user-facing changes. Verify affected links and examples. The commit hook checks staged whitespace, Go formatting, and Python and shell syntax.
3. Run `make verify`. It snapshots the working tree, including untracked files that Git would add, without changing your index. It rebuilds the worker, runs the tests, tests the host installer and compares 14 workflows serially against both baselines. The target is under one minute with warm caches.
4. Push normally. The hook checks each outgoing commit tip in isolation, regardless of unstaged edits. It reuses a signed result for the same tree, toolchain, suite and baselines for up to 24 hours. An unmatched tip requires a fresh pass. A failure blocks the push.

## Trust and performance

Pushes to `origin` send signed results as Git notes under `refs/notes/moka-verification` before updating the branch. The notes contain commit and tree IDs, tool versions, timestamps, workflow medians and a signature. Notes are public on a public remote and travel separately, so even a failed branch push or `git push --dry-run` can publish a note. Use `make verify` for a local-only check.

A maintainer can enroll a trusted workstation's public signer line in the `MOKA_VERIFICATION_SIGNERS` GitHub Actions repository variable (one `moka ssh-ed25519 …` line per key). A signature identifies the signer. Trust only machines authorized to attest that checks ran.

GitHub verifies same-repository pull requests against the base branch's code and keys configured by maintainers. Changes to verification infrastructure, stale branches, forks, missing or invalid evidence, and release tags get [independent cloud checks](project/release/README.md). Local evidence never grants review approval or permission to publish.

If any workflow exceeds either baseline by more than 15%, fix or revert the regression. Report its baseline, candidate median and percentage change. Agents may propose an exception with evidence. **Only a human maintainer** can authorize an exception or change the long-term reference. Keep benchmarks and thresholds intact. See [policy approval](project/release/README.md#policy-approval).

## Design principles

- Build an opinionated toolchain like `go` and `cargo`, not a programmable task runner like Gradle. Favor fixed conventions and static declarative `moka.toml` manifests over imperative build scripts.
- Drop the Java folder cargo cult. Put production sources in `src/main` and test sources in `src/test`, with packages starting directly under `src/main` and `src/test` and `org` stored in `moka.toml`. Never require `src/main/java/com/org/project/` directory nesting.
- Target standard OpenJDK `.class` bytecode instead of writing a custom runtime or garbage collector.
- Keep Go strictly for jobs where native startup or byte throughput matters, including 1 to 5 millisecond command-line startup, SHA-256 caching, lockfiles, parallel downloads, Unix socket communication, and fat JAR zipping. Write Java language analysis such as abstract syntax tree lint rules and test runners in Java inside the persistent worker when ready, because compiled Java bytecode in a warm daemon has near-zero runtime penalty versus Go and direct access to `jdk.compiler`.
- Prefer explicit Java and keep configuration overridable. Never scan the classpath or generate runtime bytecode proxies. Keep auditing reflective dependencies through `uses_reflection` in `moka.lock` and `moka deps`.
- Allow reflection on explicitly requested types with cached metadata only when each representative workflow's measured median is at most 15% above its own baseline median. For JSON, compare a real POST against a working codec and separately measure an app that doesn't use JSON.
- Keep the compiler loaded in the small embedded `MokaWorker` daemon over Unix domain sockets with a 128-megabyte heap cap and idle shutdown. Never force a cold `javac` startup on every edit, and fall back to direct `javac` when sockets are restricted.
- Inspect `.class` bytecode in Go through `cli/classfile.go` for main-class detection, reflection auditing, test class discovery, and public-signature ABI hashing for incremental compilation.
- Make outputs atomic and deterministic. Hash inputs with SHA-256, pin remote dependencies in TOML `moka.lock`, commit cache directories by atomic rename, write self-contained deterministic fat JARs by default, keep source directories free of `.class` files, and forward termination signals so child processes never linger.
- Keep `cli/` lean. Allow only well-maintained, zero-transitive-dependency Go packages such as `github.com/pelletier/go-toml/v2` when replacing a full format parser, and avoid single-implementation interfaces or `Abstract*`, `*Handler`, `*Strategy`, and `*Factory` layers.
- Measure every build-pipeline claim against Gradle using the pure Java benchmark suite in `bench/` run via `moka run bench`. Never parallelize build benchmark loops with virtual threads, because `MokaWorker` runs one compilation at a time, Gradle locks project directories, and overlapping suites create processor and disk contention. Use virtual threads in `bench/` only for concurrent HTTP load testing against one running server at a time after pre-warming `HttpClient`.

## Settled decisions

- Toolchain language is Go because it compiles in under a second for fast agent edit-test loops, gives 1 to 5 millisecond binary startup, keeps concurrency concise, and handles graph data structures without Rust arena indexing code.
- Config format is `moka.toml` plus a machine-generated TOML `moka.lock` lockfile parsed with `github.com/pelletier/go-toml/v2`. `moka add` edits `moka.toml` with line-level section updates to preserve user `#` comments. Local folder dependencies are hashed directly from their `.java` files on each build.
- Lint rules are configured in a `[lint]` map inside `moka.toml` using `"off"`, `"warn"`, or `"error"`, or an inline table such as `{ level = "warn" }`. Enabled rules fail `moka lint` with exit code 1 by default unless set to `"warn"`, and `--strict` treats `"warn"` as blocking.
- Dependency model is hybrid. Go-like source packages in `[dependencies]` support local folders, local JARs, and Git repositories at pinned tags or commits using Minimal Version Selection. Maven Central JARs live in a separate `[maven]` table with transitive POM resolution, parallel downloads, and bytecode `java.lang.reflect` auditing.
- Standard JSR-269 annotation processors live in a separate `[processors]` table in `moka.toml` and `[[processors]]` in `moka.lock`. When `[processors]` is empty, `moka` passes `-proc:none` to `javac`. When `[processors]` is non-empty, `moka` passes `-proc:full`, `-processorpath`, and `-s` and keeps processor JARs out of runtime `-cp` and production fat JARs. `org.projectlombok:lombok` is rejected explicitly.
- `moka build` produces a single self-contained executable fat JAR by default, copying raw compressed dependency entries through `zip.Writer.Copy`, emitting ZIP directory entries for package and resource scanning, merging `META-INF/services/*`, `META-INF/spring/*.imports`, `META-INF/spring.factories`, `META-INF/spring/aot.factories`, `META-INF/spring.handlers`, `META-INF/spring.schemas`, `META-INF/spring.tooling`, and `META-INF/spring/*.replacements`, setting `Multi-Release: true` when `META-INF/versions/` entries exist, and stripping JAR signature files and `META-INF/INDEX.LIST`.
- `src/main/resources` and `src/test/resources` are never compiled as Java sources. `moka run` puts `src/main/resources` on the runtime classpath, `moka test` puts `src/test/resources` ahead of `src/main/resources`, and `moka build` includes `src/main/resources` in fat JARs and output directories without invalidating the `.class` cache on resource edits.
- `javac` runs with `-parameters` by default so Spring MVC, Spring Data, and Jackson can read method parameter names.
- Maven POM resolution supports `<packaging>pom</packaging>` aggregate artifacts by traversing their transitive dependencies without attempting to download a `.jar` for the POM-only coordinate, loads imported BOMs in parallel, sends `User-Agent: moka/<version>`, retries HTTP 429 and transient 5xx responses, and caches JARs by coordinate.
- `moka` will not implement binary compatibility with Gradle's `org.gradle.api.Plugin` Java API. Any future plugin model must use isolated, stateless task runners with typed inputs and declared output directories.
- Never run `javac -version` on the normal execution path. Fingerprint the JDK in under a millisecond by reading the JDK `release` file in `cli/jdk.go`.
- `moka run` defaults to `.` when given no path and forwards flags after `--` to `main`. `moka build` defaults to `.`.

## Testing design

- `moka test` discovers and compiles tests ONLY from `src/test`, never treating `src/main` classes as tests.
- Two-stage cached compile compiles `src/main` through the normal build cache, then compiles `src/test` against `<mainClasses>`, main dependencies, and annotation processors through `MokaWorker`.
- `moka lint` checks `src/main` against the main dependencies and `src/test` against the cached `<mainClasses>`, the test dependencies, and the main dependencies, so production code that imports a test-only dependency still fails lint. It compiles `src/main` into the build cache first when needed, then sends the two passes to `MokaWorker` at the same time. When `src/main` has a compile error, lint reports it and skips `src/test`.
- `MokaWorker` runs one compilation at a time and never next to a lint pass. Two lint passes can run together; a pass with more than 512 kilobytes of sources runs alone. A lint pass that runs out of memory while sharing the worker is repeated alone.
- Execute tests in one fresh `java -ea` process on every run for clean static state. Inside it, `__MokaTestRunner` runs plain tests on platform threads, one test method per thread at a time: `--threads N`, else `[test] threads` in the tested project's `moka.toml`, else the processors the JVM reports, and never more threads than tests. One thread means the main thread and no other. Lines print in discovery order, each once every earlier test has finished, and the summary time runs from the first test's start to the last test's end (on one thread it is the sum of the tests). JUnit 5 suites keep JUnit's own execution.
- Stage 1 is implemented for zero-dependency plain Java `test*()` methods plus `[test.dependencies]` via `moka add --test <path|repo@ref>` and `[[test_git]]` in `moka.lock`, keeping test-only local and Git libraries strictly out of `moka run`, the `src/main` pass of `moka lint`, and production fat JARs. `cli/classfile.go` inspects compiled `src/test` `.class` files in Go to discover non-private `void test*()` methods, generates a reflection-free `__MokaTestRunner` with per-package `__MokaTestBridge` helpers for package-private access without loading `java.util.Formatter`, caches runner bytecode across test-body edits and filter changes, prints compact pass, fail, and timing lines, and supports `--filter`, `--json`, `--jvm-arg`, `--threads`, and `--timing`.
- Stage 2 is implemented for JUnit 5 via `[test.maven]` in `moka.toml` and `[[test_maven]]` in `moka.lock` via `moka add --test group:artifact:version`, automatically adding matching `junit-jupiter-engine` and `junit-platform-launcher` companions when `junit-jupiter-api` or `junit-platform-engine` is resolved while keeping test Maven JARs strictly out of `moka run`, the `src/main` pass of `moka lint`, and production fat JARs. `cli/classfile.go` scans only compiled `src/test` bytecode in Go for JUnit 5 annotations (`@Test`, `@ParameterizedTest`, `@RepeatedTest`, `@TestFactory`, `@TestTemplate`, `@Nested`, `@Suite`, `@Testable`, `@AnalyzeClasses`, `@ArchTest`, plus inherited and custom meta-annotations) and passes exact top-level class names to a cached static `__MokaJUnitRunner` (`cli/junit_runner.go`) built on `LauncherFactory` with zero classpath scanning and matching `--filter`, `--json`, `--jvm-arg`, and `--timing` behavior. Mixed projects with both JUnit 5 classes and plain `void test*()` classes run both without double-running JUnit classes.

## Repository map

- `Makefile` builds the precompiled `--release 17` Java worker JAR into `cli/worker/moka-worker.jar`, builds `cli/moka`, runs Go and Java worker tests via `make test`, copies the binary to `~/.local/bin/moka` via `make install`, symlinks `cli/moka` via `make link`, and runs benchmarks.
- `.github/workflows/release.yml` rebuilds the worker, runs `make test` with managed and explicit JDKs, verifies Gson against Gradle, and tests the packaged CLI on all four targets. Only tag pushes can publish, after every platform passes the per-workflow 15% regression limit. See [release checks](project/release/README.md).
- `install.sh` downloads the matching GitHub Release tarball, verifies its SHA-256 checksum, and installs `moka` to `~/.local/bin/moka`.
- `worker/` is a flat `--release 17` `moka` project containing `worker/src/main/worker/{MokaWorker,LintRunner,LintDiagnostic,ImportChecks}.java` and `worker/src/test/worker/LintRunnerTest.java`. It runs `JavaCompiler` compilation and `JavacTask` plus `Trees` and `DocTrees` abstract syntax tree linting over Unix domain sockets or `--stdio`.
- `cli/` contains the Go module, the embedded precompiled `cli/worker/moka-worker.jar`, tests, `cli/examples/Hello.java`, and the compiled binary `cli/moka`.
- `cli/main.go` dispatches commands, including `new` and `init`, wires standard input and output, forwards `SIGINT` and `SIGTERM`, executes `java`, and packages deterministic fat JARs.
- `cli/test_cmd.go` and `cli/junit_runner.go` implement `moka test` with two-stage cached compilation of `src/main` and `src/test`, Go bytecode discovery strictly in `src/test` for both Stage 1 `void test*()` methods and Stage 2 JUnit 5 classes, cached runner compilation, `-ea` execution on threads, `--filter`, `--json`, `--threads`, and `--timing`.
- `cli/lint.go` delegates linting of `src/main` and `src/test` to `MokaWorker` over Unix sockets or one-shot `--stdio`, applies `moka.toml` `[lint]` levels, filters `--file` findings, and formats plain or `--json` output.
- `cli/manifest.go` reads and writes `moka.toml` and TOML `moka.lock` with `github.com/pelletier/go-toml/v2`, preserves comments on `moka add`, rejects unknown manifest keys, and computes remote dependency hashes so unchanged manifests skip resolution.
- `cli/deps.go` resolves and compiles local source folders, local JARs, Git source repositories, Maven runtime dependencies, and separate JSR-269 annotation processors with Minimal Version Selection, cycle detection, and SHA-256 verification.
- `cli/maven.go` parses Maven Central POM XML files, parent POM chains, properties, `<dependencyManagement>`, BOM imports, and exclusions, and downloads JARs in parallel.
- `cli/setup.go` provisions the pinned Temurin 25 JDK at install time. `cli/jdk.go` reads the `release` file from `MOKA_JAVA_HOME` or the managed JDK. Run `./cli/moka setup` before local tests unless you set the override.
- `cli/compiler.go` discovers single `.java` files, `src/main` trees, or `src/test` trees, checks the cache, invokes `MokaWorker` or direct `javac` with classpaths and processor flags, inspects emitted classes, and commits cache entries.
- `cli/incremental.go` tracks per-class bytecode ABI hashes and class dependency graphs so method-body edits recompile only the edited file and public signature edits recompile only affected dependents.
- `cli/integration_test.go` holds offline end-to-end CLI integration tests covering `init`, `add`, `sync`, `deps`, `run`, `build`, `test`, `lint`, `daemon`, `clean`, Maven BOM and resource merging, annotation processor isolation, and incremental ABI cascades.
- `cli/cache.go` computes the SHA-256 build key across sources, compiler flags, JDK fingerprint, classpath tokens, and processor tokens, and commits cache entries atomically.
- `cli/daemon.go` extracts embedded `cli/worker/moka-worker.jar` into the cache and manages the persistent `worker.MokaWorker` process over a Unix domain socket with base64 single-line framing and a 5-minute idle exit timer.
- `cli/classfile.go` parses JVM `.class` bytecode in Go to detect main classes, discover `void test*()` methods, and audit `java/lang/reflect/` usage across JARs and compiled directories.
- `bench/` is a flat `moka` project with `bench/moka.toml` and `bench/src/main/{Bench,Proc,Stats,HttpBench}.java`. It benchmarks three targets: `bench/single-file/Hello.java`, `bench/gson-app` versus `bench/gradle-gson-app` with Maven Central Gson, and `bench/moka-app` versus `bench/gradle-app` for the 18-file HTTP server on `127.0.0.1:8090` by default or `PORT` if set.

## Historical benchmark results

These measurements used macOS Apple Silicon with Temurin JDK 21 and Gradle 9.7.1 against the projects in `bench/`. For current pass/fail criteria, see [release checks](project/release/README.md#what-blocks-a-release).

- Plain single file warm edited build takes 16.9 milliseconds in `moka` versus 286.3 milliseconds in `javac`, and cached `moka run` takes 50.1 milliseconds versus 254.0 milliseconds for `java Hello.java`.
- Maven Central Gson warm fat JAR build takes 36.6 milliseconds in `moka` versus 454.1 milliseconds for a thin JAR in Gradle with configuration cache.
- Multi-file 18-file HTTP server warm edited build takes 46.3 to 83.8 milliseconds in `moka` versus 729.7 to 745.1 milliseconds in Gradle with configuration cache, and cached build takes 5.4 to 12.3 milliseconds versus 529.8 to 630.5 milliseconds.
- Editing 1 file, compiling the 18-file server, starting it, and returning HTTP 200 on `GET /get` takes 166.1 to 219.7 milliseconds in `moka` versus 2490.0 to 2736.6 milliseconds in Gradle with configuration cache.
- Resident daemon memory is 35 to 104 megabytes for the `moka` compiler worker versus 158 to 415 megabytes for the Gradle daemon.
- Steady-state HTTP response latency on `GET /get` matches across both tools at roughly 0.14 to 0.18 milliseconds median because both produce identical `.class` bytecode on the same OpenJDK runtime.
- Live Maven Central MapStruct 1.6.3 annotation processing verified generating `AuthorMapperImpl.class` with 39.2-millisecond cached `moka run`, 1.3-millisecond cached fat JAR build, and `mapstruct-processor` excluded from the fat JAR.
- `moka test` cached run executes in 50.9 milliseconds total on a fresh `java -ea` JVM, and editing only a test method body hits cache on both `src/main` and the generated test runner while recompiling `src/test` in about 17 milliseconds.

## Working rules and commands

- Clean up any `MokaWorker` daemon started in Go tests through `t.Cleanup` so `go test` leaves no background processes.
- Keep `bench/moka-app/src` and `bench/gradle-app/src` identical whenever modifying the benchmark app.
- `make install` copies `cli/moka` into `~/.local/bin/moka`. `make link` symlinks it instead. Ask before changing an existing installation.

Run the full benchmark suite with `make bench` or select one of these commands:

```sh
./cli/moka run bench --single
./cli/moka run bench --gson
./cli/moka run bench --multifile
./cli/moka run bench --response-only
```

## Planned stages

1. Add `moka ide` project file generation for IntelliJ and VS Code from `moka.toml` and `moka.lock`.
2. Build small, focused Java libraries alongside [moka-arch](https://github.com/xgrimauu/moka-arch) and [moka-web](https://github.com/xgrimauu/moka-web).
3. Add optional `moka build --native` integration for GraalVM Native Image on reflection-free projects.
