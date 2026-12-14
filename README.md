# ja

Java is a great language buried under twenty years of build and framework cargo cult.

Modern OpenJDK starts in tens of milliseconds, compiles hot code fast, and ships records, pattern matching, virtual threads, and a strong standard library. What slows Java down is everything stacked on top of it. Five empty folders before your first source file, imperative Groovy build scripts, half-gigabyte build daemons, and reflection containers that scan the whole classpath at boot all hide how fast plain Java already is.

`ja` is a different way to work with Java. You get the edit, compile, test, and run loop of Go or C while writing standard Java on OpenJDK.

## What to expect

`ja` is an early, working toolchain built in the open. It already compiles, tests, lints, and packages real multi-file Java services with Maven Central dependencies, JSR-269 annotation processors like MapStruct, and resource directories.

Day to day, working in a `ja` project looks like this:

- You open a flat project with `ja.toml`, `src/main`, and `src/test`.
- You run `ja run`, `ja test`, or `ja lint` and get an answer in tens of milliseconds on warm builds.
- You ship one deterministic executable fat JAR from `ja build` with no wrapper scripts or assembly plugins.
- Every remote dependency is pinned by SHA-256 in `ja.lock`, and `ja deps` shows you which dependencies touch `java.lang.reflect`.
- Command output is short, readable, and available as `--json` for scripts and coding agents.

## What `ja` is not

`ja` is not a drop-in replacement for Gradle or Maven.

It does not read `build.gradle` or `pom.xml` project files, it does not implement Gradle's `org.gradle.api.Plugin` API, and it is not a general-purpose programmable task runner. Trying to stay compatible with Gradle plugins would bring back Groovy, Kotlin DSL compilation, mutable task graphs, and gigabyte build daemons.

`ja` follows the `go` and `cargo` model instead. Fixed directory conventions and one static `ja.toml` manifest replace scripted builds.

## Priorities and limitations

### Priorities

1. Sub-second edit, compile, test, and lint loops on OpenJDK.
2. Flat, readable project layouts without `src/main/java/com/company/team/` folder nesting.
3. Explicit code over hidden runtime reflection, classpath scanning, and bytecode proxies.
4. Deterministic builds with SHA-256 caching, hash-pinned lockfiles, and clean source trees.
5. Small resource footprint, with the persistent Java compiler worker capped at 128 megabytes of heap.
6. Machine-readable output through `--json` and `--timing` flags.

### Current limitations

- Single-module projects only right now. Multi-module workspaces are not implemented yet.
- No Gradle or Maven plugin compatibility, by design.
- `org.projectlombok:lombok` is rejected explicitly. Standard JSR-269 processors like MapStruct are supported in `[processors]`.
- Testing supports both zero-dependency `void test*()` methods and JUnit 5 via `[test.maven]`. See [docs/testing.md](docs/testing.md) for how testing works today.
- No IntelliJ or Eclipse import plugin yet for syncing `ja.toml` automatically.
- No remote build cache or Maven publishing command yet.
- Developed and benchmarked on macOS and Linux. Windows is untested.

## Quick start

Install the latest prebuilt binary on macOS or Linux with no Go toolchain required. Only JDK 17 or newer is needed at runtime, or JDK 25 when using `ja-arch` or `ja-web`:

```sh
curl -fsSL https://raw.githubusercontent.com/xgrimauu/ja/main/install.sh | sh
```

The installer detects your OS and CPU architecture, verifies the SHA-256 checksum against `checksums.txt`, and places `ja` in `~/.local/bin/ja`. The release archive is under 3 MiB compressed and unpacks to a single 7 MiB static binary with `ja-worker.jar` embedded inside. Set `JA_VERSION=v0.3.0` to pin a release or `JA_INSTALL_DIR=/usr/local/bin` to change the target directory. Make sure `~/.local/bin` is on your `PATH`:

```sh
export PATH="$HOME/.local/bin:$PATH"
```

To build and install from source instead, install Go 1.24 or newer and JDK 17 or newer:

```sh
git clone https://github.com/xgrimauu/ja.git
cd ja
make install
```

`make install` compiles `cli/worker/ja-worker.jar` and `cli/ja` and copies the standalone binary to `~/.local/bin/ja`. Use `make link` if you are developing `ja` itself and want `~/.local/bin/ja` symlinked to `cli/ja`.

Create a project and run it:

```sh
ja init --org com.example my-app
cd my-app
ja run
```

You can also run a single `.java` file with no manifest at all:

```sh
ja run cli/examples/Hello.java world
```

## Project layout and `ja.toml`

Packages start directly under `src/main` and `src/test`. Your organization lives once in `ja.toml` instead of repeating `src/main/java/com/company/project/` across every folder.

```text
my-app/
  ja.toml
  ja.lock
  src/
    main/
      Main.java
      http/
        Router.java
      resources/
        application.yml
    test/
      RouterTest.java
      resources/
        application.yml
```

Here is a full example of `ja.toml` using local packages, Git test packages, Maven Central dependencies, annotation processors, and lint rules:

```toml
# Project metadata and target Java release
org = "com.example"
name = "orders-api"
java = 25
main = "Main"

# Source dependencies: local directories or pinned Git repositories
[dependencies]
ja-json = "../ja-json"

# Test-only source dependencies: excluded from ja run, ja lint, and fat JARs
[test.dependencies]
ja-arch = "github.com/xgrimauu/ja-arch@v0.1.0"

# Test-only Maven JARs: excluded from ja run, ja lint, and fat JARs
[test.maven]
"org.junit.jupiter:junit-jupiter" = "5.11.4"

# Existing Maven Central JARs with transitive POM resolution
[maven]
"org.mongodb:mongodb-driver-sync" = "5.6.4"
"org.mapstruct:mapstruct" = "1.6.3"

# Compile-time JSR-269 annotation processors: excluded from runtime classpaths
[processors]
"org.mapstruct:mapstruct-processor" = "1.6.3"

# Lint levels: "off", "warn", or "error"
[lint]
wildcard-import = "off"
unused-import = "error"
rawtypes = "warn"
```

Every remote dependency is pinned by commit or URL and SHA-256 in `ja.lock`. `ja` scans dependency bytecode for `java.lang.reflect` and reports it in `ja deps` so hidden reflection stays visible.

## How it stays fast

- Native startup and hashing happen in Go. Cache keys hash sources, compiler flags, dependencies, and the JDK `release` file with SHA-256. It never spawns `javac -version`.
- Compilation and linting run inside a small persistent Java worker over a Unix domain socket, capped at 128 megabytes of heap with automatic idle shutdown. You never pay cold `javac` startup on every edit.
- Incremental compilation hashes each class's public bytecode ABI and tracks class dependencies in Go. Method-body edits recompile only the edited file, while public signature changes recompile only affected dependents.
- `ja test` scans compiled `src/test` bytecode in Go for `void test*()` methods and JUnit 5 annotations, generates or reuses a cached runner, and runs tests in a fresh `java -ea` process. See [docs/testing.md](docs/testing.md).
- `ja lint` combines `javac -Xlint` warnings with Java abstract syntax tree rules written against `jdk.compiler` inside the same warm worker.
- `ja build` outputs one deterministic, self-contained executable fat JAR by default.

## Benchmarks

All benchmark numbers below are local measurements on an Apple Silicon MacBook Pro against a warm Gradle 9.7.1 daemon with `--configuration-cache` enabled.

### Repository benchmarks

Measured on Temurin JDK 21 using the projects in `bench/`. Run `make bench` to reproduce these locally.

| Workload | Baseline | ja |
| --- | --- | --- |
| Single file edit and compile | 286.3 ms with javac | 16.9 ms |
| Single file cached run | 254.0 ms with java | 50.1 ms |
| Gson fat JAR edit and build | 454.1 ms thin JAR in Gradle | 36.6 ms fat JAR |
| 18-file HTTP server cached build | 530 to 631 ms in Gradle | 5 to 12 ms |
| 18-file HTTP server edit and compile | 730 to 745 ms in Gradle | 46 to 84 ms |
| Edit, compile, boot, and first HTTP 200 | 2,490 to 2,737 ms in Gradle | 166 to 220 ms |
| Daemon resident memory | 158 to 415 MiB in Gradle | 35 to 104 MiB |

Steady-state HTTP latency on the 18-file server is identical across both tools because both emit standard `.class` bytecode on the same OpenJDK runtime.

### Local service benchmarks

Measured locally on Temurin JDK 25.0.2 against a private MongoDB HTTP service not included in this repository, comparing Spring Boot 4.0.5 with Gradle, JUnit 5, and ArchUnit 1.5.1 against plain Java 25 with `ja`, `mongodb-driver-sync`, and [ja-arch](https://github.com/xgrimauu/ja-arch). Full methodology and numbers are in [docs/benchmarks.md](docs/benchmarks.md).

| Metric | Gradle and Spring Boot | ja and plain Java 25 | Ratio |
| --- | --- | --- | --- |
| Cached no-change build | 281.2 ms | 6.9 ms | 40.6x faster |
| Edit 1 file and build fat JAR | 503.4 ms | 177.0 ms | 2.8x faster |
| Fat JAR size | 25.98 MiB | 2.54 MiB | 10.2x smaller |
| Cold JAR startup to first HTTP 200 | 1,047.2 ms | 149.8 ms | 7.0x faster |
| Run 4 unit tests with main cached | 571.6 ms | 39.9 ms | 14.3x faster |
| Run 8 tests with ArchUnit vs ja-arch | 1,087.8 ms | 63.5 ms | 17.1x faster |
| Architecture check inside the JVM | 375.0 ms | 26.6 ms | 14.1x faster |
| Daemon resident memory | 613.8 MiB | 232.0 MiB | 2.6x smaller |

## Commands

Manage projects and dependencies:

```sh
ja init --org com.example my-app
ja add ../my-lib
ja add --test github.com/xgrimauu/ja-arch@v0.1.0
ja add com.google.code.gson:gson:2.11.0
ja add --processor org.mapstruct:mapstruct-processor:1.6.3
ja deps
ja deps --json
ja sync
```

Run and build:

```sh
ja run
ja run --timing
ja run -- --port 8080
ja build
ja build -o app.jar
ja build -o build/classes
```

Test and lint:

```sh
ja test
ja test --filter RouterTest#testGet
ja test --json
ja test --timing
ja lint
ja lint --file src/main/Main.java
ja lint --strict
ja lint --json
```

Inspect the worker and cache:

```sh
ja daemon status
ja daemon start
ja daemon stop
ja clean
ja clean --all
ja version
```

## Plans for the ecosystem

The build tool is only half the story. Modern Java already has virtual threads, `HttpServer`, `HttpClient`, records, and `java.lang.classfile` in the JDK. Most everyday backend work does not need megabytes of reflection frameworks on top of it.

The plan is to grow a small set of explicit, reflection-free Java libraries distributed as pinned Git source packages alongside `ja`:

1. [ja-arch](https://github.com/xgrimauu/ja-arch) enforces package, layer, and controller method-return rules including nested response fields in 19 kilobytes of Java 25 source using `java.lang.classfile` with zero external JARs.
2. [ja-web](https://github.com/xgrimauu/ja-web) provides a zero-dependency, reflection-free JSON web server on `jdk.httpserver` and virtual threads with separated server configuration and domain route declarations.
3. Small focused packages for outbound HTTP (`ja-http`), compile-time JSON serialization without reflection, explicit SQL, and structured logging will follow the same zero-magic rule.
4. Editor sync (`ja ide`) will generate IntelliJ and VS Code metadata from `ja.toml` and `ja.lock` without maintaining custom editor plugins.
5. Optional GraalVM Native Image builds via `ja build --native` become straightforward once projects and libraries stay free of runtime reflection.

## Documentation

- [MANIFESTO.md](MANIFESTO.md) lays out the principles behind `ja` and why plain modern OpenJDK replaces heavy build and framework layers.
- [docs/agents.md](docs/agents.md) gives coding agents concrete rules and examples for writing idiomatic `ja` code without falling back to Gradle, Spring Boot, or Lombok habits.
- [docs/testing.md](docs/testing.md) explains how `ja test` discovers, compiles, caches, filters, and runs both plain Stage 1 tests and JUnit 5 suites.
- [docs/benchmarks.md](docs/benchmarks.md) lists all local benchmark numbers and methodology for both `bench/` and the local JDK 25 service comparison.

## Requirements and environment

`ja` requires JDK 17 or newer on `PATH`, `JAVA_HOME`, or `JA_JAVA_HOME`, plus Go to build from source.

- `JA_JAVA_HOME` overrides `JAVA_HOME` and `PATH` for JDK discovery.
- `JA_CACHE_DIR` overrides the cache directory.
- `JA_MAVEN_REPO` overrides the Maven repository URL. The default is Maven Central.
- `JA_DAEMON_IDLE_SECONDS` sets the worker idle timeout in seconds. The default is 300.
