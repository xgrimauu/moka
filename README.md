# moka

Java is a great language buried under twenty years of build and framework cargo cult. 

Lets change that.

`moka` is a different way to work with Java. You get the edit, compile, test, and run loop of Go or C while writing standard Java. 

**For coding agents:** [Build a Java application with Moka](docs/agents.md) · [Contribute to Moka itself](CONTRIBUTING.md)

## What to expect

`moka` is an early, working toolchain built in the open. It already compiles, tests, lints, and packages real multi-file Java services with Maven Central dependencies, JSR-269 annotation processors like MapStruct, and resource directories.

Day to day, working in a `moka` project looks like this:

- You open a flat project with `moka.toml`, `src/main`, and `src/test`.
- You run `moka run`, `moka test`, or `moka lint` and get an answer in tens of milliseconds on warm builds.
- You ship one deterministic executable fat JAR from `moka build` with no wrapper scripts or assembly plugins.
- Every remote dependency is pinned by SHA-256 in `moka.lock`, and `moka deps` shows you which dependencies touch `java.lang.reflect`.
- Command output is short, readable, and available as `--json` for scripts and coding agents.

## What `moka` is not

`moka` is not a drop-in replacement for Gradle or Maven.

It does not read `build.gradle` or `pom.xml` project files, it does not implement Gradle's `org.gradle.api.Plugin` API, and it is not a general-purpose programmable task runner. Trying to stay compatible with Gradle plugins would bring back Groovy, Kotlin DSL compilation, mutable task graphs, and gigabyte build daemons.

`moka` follows the `go` and `cargo` model instead. Fixed directory conventions and one static `moka.toml` manifest replace scripted builds.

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
- No IntelliJ or Eclipse import plugin yet for syncing `moka.toml` automatically.
- No remote build cache or Maven publishing command yet.
- Developed and benchmarked on macOS and Linux. Windows is untested.

## Quick start

**Managed JDK prototype (this branch only).** From the checkout root, use Go 1.24+ and `tar` on macOS or glibc Linux (ARM64 or x86-64). The compiler worker is already in the checkout. To try the prototype in a subshell without replacing your installed CLI:

```sh
(
  unset MOKA_JAVA_HOME
  go build -C cli -o moka . &&
  ./cli/moka setup &&
  ./cli/moka new hello &&
  ./cli/moka run hello &&
  ./cli/moka build -o hello.jar hello &&
  ./cli/moka run hello.jar
)
```

`moka setup` downloads a full Temurin 25.0.5.1+2 JDK (120–142 MB) from Eclipse Adoptium, verifies its SHA-256, and checks both launchers. It reuses the same installation under `~/.moka/toolchains` on later runs. `moka setup --offline` checks readiness without downloading. `moka clean --all` keeps the JDK. The prototype installer runs setup before replacing the CLI. Builds never download a JDK.

### Published release

Install [Moka v0.4.0](https://github.com/xgrimauu/moka/releases/tag/v0.4.0) on macOS or Linux. Builds require JDK 25. If your default JDK differs, set `MOKA_JAVA_HOME` to your JDK 25 directory first. On macOS, use `export MOKA_JAVA_HOME="$(/usr/libexec/java_home -F -v 25)"`.

```sh
curl -fsSL https://raw.githubusercontent.com/xgrimauu/moka/v0.4.0/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
moka version
```

Check that `moka version` reports JDK 25. Then create a project and run it to print `Hello from my-app!`:

```sh
moka new --org com.example my-app
cd my-app
moka run
```

### Try a JSON service

Try the [moka-web v0.4.0](https://github.com/xgrimauu/moka-web/tree/v0.4.0) example. It tests and runs a POST endpoint that echoes a Java record.

```sh
git clone --branch v0.4.0 --depth 1 https://github.com/xgrimauu/moka-web.git
cd moka-web
moka test examples/echo
moka run examples/echo
```

In another terminal, try `curl -H 'Content-Type: application/json' -d '{"text":"hello"}' http://127.0.0.1:8097/echo`. See the [walkthrough](docs/agents.md#json-echo-service) to build your own service.

### Project commands

To install from source, clone this repository and run `make install` from its root with Git, Make, Go 1.24+ and JDK 25 on `PATH`. Use `make link` if you want `~/.local/bin/moka` symlinked to the checkout's `cli/moka`.

`moka new <path>` creates a new directory and refuses to overwrite an existing one. For an existing directory, run `moka init` inside it or `moka init <path>` from outside. Both commands keep the directory name as the project name unless you pass `--name`.

**Migrating from 0.3.0:** the positional argument to `init` is now a directory. To name the project in the current directory, use `moka init --name my-app`.

From the `moka` checkout, you can also run a single `.java` file with no manifest at all:

```sh
moka run cli/examples/Hello.java world
```

## Project layout and `moka.toml`

Packages start directly under `src/main` and `src/test`. Your organization lives once in `moka.toml` instead of repeating `src/main/java/com/company/project/` across every folder.

```text
my-app/
  moka.toml
  moka.lock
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

Here is a full example of `moka.toml` using Git packages, Maven Central dependencies, annotation processors, and lint rules:

```toml
# Project metadata and target Java release
org = "com.example"
name = "orders-api"
java = 25
main = "Main"

# Source dependencies: local directories or pinned Git repositories
[dependencies]
moka-web = "github.com/xgrimauu/moka-web@v0.4.0"

# Threads for void test*() tests: one per processor by default, 1 runs them one after another
[test]
threads = 4

# Test-only source dependencies: excluded from moka run and fat JARs; moka lint sees them from src/test only
[test.dependencies]
moka-arch = "github.com/xgrimauu/moka-arch@v0.2.0"

# Test-only Maven JARs: excluded from moka run and fat JARs; moka lint sees them from src/test only
[test.maven]
"org.junit.jupiter:junit-jupiter" = "5.11.4"

# Existing Maven Central JARs with transitive POM resolution
[maven]
"org.mongodb:mongodb-driver-sync" = "5.6.4"
"org.mapstruct:mapstruct" = "1.6.3"

# Compile-time JSR-269 annotation processors: excluded from runtime classpaths
[processors]
"org.mapstruct:mapstruct-processor" = "1.6.3"
"io.avaje:avaje-jsonb-generator" = "3.17"

# Lint levels: "off", "warn", or "error"
[lint]
wildcard-import = "off"
unused-import = "error"
rawtypes = "warn"
```

Every remote dependency is pinned by commit or URL and SHA-256 in `moka.lock`. `moka` scans dependency bytecode for `java.lang.reflect` and reports it in `moka deps` so hidden reflection stays visible.

`native-access = true` is off by default. It starts `moka run` and `moka test` with `--enable-native-access=ALL-UNNAMED` and writes `Enable-Native-Access: ALL-UNNAMED` into the manifest of the JAR `moka build` writes, so `java -jar` needs no flag either. Set it when a dependency such as `org.xerial:sqlite-jdbc` loads native code and the JDK prints `WARNING: A restricted method`. It applies only to the project you run, test or build, never through a dependency's `moka.toml`.

`[test] threads` is the number of threads `moka test` runs `void test*()` tests on. Leave it out to get one per processor. Set `threads = 1` when tests share static state, files or ports. `moka test --threads <N>` wins over it, and it applies only to the project you test, never through a dependency's `moka.toml`.

## How it stays fast

- Native startup and hashing happen in Go. Cache keys hash sources, compiler flags, dependencies, and the JDK `release` file with SHA-256. Only setup runs `javac -version`.
- Compilation and linting run inside a small persistent Java worker over a Unix domain socket, capped at 128 megabytes of heap with automatic idle shutdown. You never pay cold `javac` startup on every edit.
- Incremental compilation hashes each class's public bytecode ABI and tracks class dependencies in Go. Method-body edits recompile only the edited file, while public signature changes recompile only affected dependents.
- `moka test` scans compiled `src/test` bytecode in Go for `void test*()` methods and JUnit 5 annotations, generates or reuses a cached runner, and runs tests in one fresh `java -ea` process, with `void test*()` tests on one thread per processor. See [docs/testing.md](docs/testing.md).
- `moka lint` combines `javac -Xlint` warnings with Java abstract syntax tree rules written against `jdk.compiler` inside the same warm worker. It checks `src/main` and `src/test` with the same `[lint]` levels.
- `moka build` outputs one deterministic, self-contained executable fat JAR by default.

## Benchmarks

All benchmark numbers below are local measurements on an Apple Silicon MacBook Pro against a warm Gradle 9.7.1 daemon with `--configuration-cache` enabled.

### Repository benchmarks

Measured on Temurin JDK 21 using the projects in `bench/`. Run `make bench` to reproduce these locally.

| Workload | Baseline | moka |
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

Measured locally on Temurin JDK 25.0.2 against a private MongoDB HTTP service not included in this repository, comparing Spring Boot 4.0.5 with Gradle, JUnit 5, and ArchUnit 1.5.1 against plain Java 25 with `moka`, `mongodb-driver-sync`, and [moka-arch](https://github.com/xgrimauu/moka-arch). Full methodology and numbers are in [docs/benchmarks.md](docs/benchmarks.md).

| Metric | Gradle and Spring Boot | moka and plain Java 25 | Ratio |
| --- | --- | --- | --- |
| Cached no-change build | 281.2 ms | 6.9 ms | 40.6x faster |
| Edit 1 file and build fat JAR | 503.4 ms | 177.0 ms | 2.8x faster |
| Fat JAR size | 25.98 MiB | 2.54 MiB | 10.2x smaller |
| Cold JAR startup to first HTTP 200 | 1,047.2 ms | 149.8 ms | 7.0x faster |
| Run 4 unit tests with main cached | 571.6 ms | 39.9 ms | 14.3x faster |
| Run 8 tests with ArchUnit vs moka-arch | 1,087.8 ms | 63.5 ms | 17.1x faster |
| Architecture check inside the JVM | 375.0 ms | 26.6 ms | 14.1x faster |
| Daemon resident memory | 613.8 MiB | 232.0 MiB | 2.6x smaller |

## Commands

Manage projects and dependencies:

```sh
moka new --org com.example my-app
cd my-app
moka add ../my-lib
moka add --test github.com/xgrimauu/moka-arch@v0.2.0
moka add com.google.code.gson:gson:2.11.0
moka add --processor org.mapstruct:mapstruct-processor:1.6.3
moka deps
moka deps --json
moka sync
```

Run and build:

```sh
moka run
moka run --timing
moka run -- --port 8080
moka build
moka build -o app.jar
moka build -o build/classes
```

Test and lint:

```sh
moka test
moka test --filter RouterTest#testGet
moka test --json
moka test --threads 1
moka test --timing
moka lint
moka lint --file src/main/Main.java
moka lint --file src/test/RouterTest.java
moka lint --strict
moka lint --json
```

Inspect the worker and cache:

```sh
moka daemon status
moka daemon start
moka daemon stop
moka clean
moka clean --all-projects
moka clean --all
moka version
```

`moka clean [dir]` removes the build outputs of one project (default: the current directory), so its next `run`, `build` or `test` recompiles `src/main` and `src/test`. Other projects, dependencies and the compiler worker stay. `moka clean --all-projects` removes the build outputs of every project on this machine and stops the compiler worker. `moka clean --all` also removes the downloaded dependencies.

`moka clean` finds a project's outputs from its current sources and `moka.toml`, with and without `--enable-preview`. It never downloads, compiles or starts the worker. Outputs of earlier versions of the sources, or built with an explicit `--release`, stay until `moka clean --all-projects`. An output that an identical checkout, or a project that depends on this one, shares is removed too, and that project recompiles it once.

## Plans for the ecosystem

The build tool is only half the story. Modern Java already has virtual threads, `HttpServer`, `HttpClient`, records, and `java.lang.classfile` in the JDK. Most everyday backend work does not need megabytes of reflection frameworks on top of it.

Moka libraries are distributed as pinned Git source packages:

1. [moka-arch](https://github.com/xgrimauu/moka-arch) enforces package, layer, and controller method-return rules including nested response fields in 19 kilobytes of Java 25 source using `java.lang.classfile` with zero external JARs.
2. [moka-web](https://github.com/xgrimauu/moka-web) provides an HTTP server on `jdk.httpserver` and virtual threads. Its JSON codec uses [avaje-jsonb](https://avaje.io/jsonb/), whose annotation processor generates record adapters at compile time instead of reflecting at runtime.

Planned features:

3. Focused packages for outbound HTTP (`moka-http`), explicit SQL, and structured logging.
4. Editor sync (`moka ide`) will generate IntelliJ and VS Code metadata from `moka.toml` and `moka.lock` without maintaining custom editor plugins.
5. Optional GraalVM Native Image builds via `moka build --native` become straightforward once projects and libraries stay free of runtime reflection.

## Documentation

- [MANIFESTO.md](MANIFESTO.md) lays out the principles behind `moka` and why plain modern OpenJDK replaces heavy build and framework layers.
- [Application guide](docs/agents.md) covers project layout, dependencies, tests, and an example JSON service.
- [Contributor guide](CONTRIBUTING.md) covers developing the Moka toolchain, local checks, and performance requirements.
- [docs/testing.md](docs/testing.md) explains how `moka test` discovers, compiles, caches, filters, and runs both plain Stage 1 tests and JUnit 5 suites.
- [docs/benchmarks.md](docs/benchmarks.md) lists all local benchmark numbers and methodology for both `bench/` and the local JDK 25 service comparison.
- [Release checks](project/release/README.md) cover installation and enforce a 15% slowdown limit per workflow against the latest stable and long-term reference releases.

## Requirements and environment

`moka` requires JDK 25. Check its location and version with `moka version`. Both `new` and `init` default to `java = 25`. Use `--java` to target an older Java release with the JDK 25 compiler.

By default, `java = 25` uses the installed JDK 25 APIs. Use `--release 25` to
restrict compilation to the API signatures shipped in `ct.sym`. Moka passes
`--release` automatically for older targets, preview features and projects
with a declared target and annotation processors.

- In the prototype, set `MOKA_JAVA_HOME` to an existing JDK 25 directory during installation and use to skip the managed JDK. Moka ignores `JAVA_HOME` and `PATH` when selecting Java. To switch back, unset the override and run `moka setup`.
- `MOKA_CACHE_DIR` overrides the cache directory.
- `MOKA_MAVEN_REPO` overrides the Maven repository URL. The default is Maven Central.
- `MOKA_DAEMON_IDLE_SECONDS` sets the worker idle timeout in seconds. The default is 300.
