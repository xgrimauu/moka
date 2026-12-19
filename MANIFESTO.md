# The Moka manifesto

Java is a fast, capable language hidden under twenty years of build-tool and framework cargo cult.

Modern OpenJDK starts in under 100 milliseconds, runs virtual threads in `java.base`, compiles hot code cleanly, and ships records, sealed interfaces, pattern matching, `HttpServer`, `HttpClient`, and `java.lang.classfile` in the standard library. Nothing in the JVM requires five empty folders before your first source file, imperative Groovy build scripts, half-gigabyte build daemons, or reflection containers that scan every JAR on the classpath at startup.

`moka` starts from what OpenJDK actually is today instead of preserving habits from Java 1.4.

## Principles

### 1. Flat projects, static manifests

Put production sources in `src/main`, test sources in `src/test`, and resources in `src/main/resources` and `src/test/resources`. Declare your organization once in `moka.toml` instead of repeating `src/main/java/com/company/team/service/` across every directory.

One static `moka.toml` file and one hash-pinned `moka.lock` file replace scripted builds. Build behavior should be obvious from reading twenty lines of TOML, not debugged inside a Turing-complete plugin graph.

### 2. Explicit code over hidden magic

Wire dependencies through constructors in `main`, read execution order top to bottom, and declare HTTP routes as plain Java data. When you rename a parameter or remove a dependency, `javac` catches the break in 100 milliseconds instead of failing three seconds into startup after scanning annotations across a hundred JARs.

Skip single-implementation interfaces, `Abstract*` base classes, `@Order` lists, and runtime bytecode proxies. Add an abstraction only when a second real implementation earns it.

### 3. Fast feedback, visible reflection

Prefer plain Java and keep configuration explicit. Never scan the classpath. A library may inspect an explicitly requested type on first use and cache its metadata, provided measurements show that each representative workflow's median time is at most 15% above its own baseline median.

`moka` audits dependency bytecode for `java.lang.reflect` and reports it in `moka.lock` and `moka deps`. Reflective Maven Central libraries and standard JSR-269 annotation processors remain supported. Compiler patches like Lombok do not.

### 4. Sub-second feedback changes how you work

Waiting two to five seconds on every edit or test run breaks focus for humans and wastes turns for coding agents. Speed is not polish added at the end. It shapes the entire toolchain:

- Native startup, SHA-256 caching, lockfiles, bytecode inspection, and fat JAR zipping run in Go.
- Compilation and AST linting stay warm inside one persistent Java worker capped at 128 megabytes of heap.
- Test discovery inspects compiled `src/test` bytecode directly in Go so plain tests run with zero reflection and JUnit 5 suites run with zero classpath scanning.

### 5. Small libraries over monolith frameworks

Most backend services need routing, JSON, database queries, configuration, and tests. None of those require a 40-megabyte reflection container.

The `moka` ecosystem favors small Java 25 libraries you can use independently:

- [moka-arch](https://github.com/xgrimauu/moka-arch) checks dependencies and method return types with `java.lang.classfile`, without reflection.
- [moka-web](https://github.com/xgrimauu/moka-web) serves HTTP routes on `jdk.httpserver` and virtual threads.

### 6. Boring code serves humans and agents equally

Code that reads top to bottom with explicit types and wiring is easier for a teammate to debug and for a coding agent to edit. `moka test`, `moka lint` and `moka deps` offer `--json` for scripts and agents.

### 7. Fast feedback for contributors

Developing Moka should feel as responsive as using it. Run correctness, installation and performance checks locally. Reuse verified results for unchanged inputs. A trusted signature lets a pull request skip redundant work. Every release still gets independent certification on all supported platforms.

Measure each workflow against both the latest stable release and a long-term reference. A sequence of small slowdowns must remain visible. Investigate any median more than 15% above either baseline. An exception requires measurements, a human decision, explicit limits and an expiry date. Agents may propose an exception; only a maintainer can approve one.

These are [contributor responsibilities](CONTRIBUTING.md). Applications built with Moka inherit none of the repository's verification infrastructure.

## Why this matters in practice

Moving a real 469-file production MongoDB service off Gradle and Spring Boot 4 onto `moka` and plain Java 25 produced these local numbers on an Apple Silicon MacBook Pro with Temurin JDK 25:

- Cold JAR startup to first HTTP 200 dropped from 2,569 milliseconds to 391 milliseconds, 6.57x faster.
- Single-file edit to first HTTP 200 dropped from 2,495 milliseconds to 537 milliseconds, 4.65x faster.
- Single-file edit to compiled classes dropped from 767 milliseconds to 149 milliseconds, 5.16x faster.
- Steady-state MongoDB HTTP GET median latency dropped from 1,483 microseconds to 552 microseconds, 2.68x faster, returning identical JSON responses.
- Live JVM memory after load dropped from 452 MiB to 183 MiB, 2.46x smaller.
- Fat JAR size dropped from 99.8 MiB to 62.7 MiB, and transitive dependency JARs dropped from 185 to 99.

The service did not switch languages or rewrite the JVM. It only stopped paying for layers it did not need.

## What `moka` refuses to become

`moka` will not become a programmable task runner, a Gradle plugin host, or a general framework container. Every addition to the toolchain or its companion libraries must earn its weight in daily speed, clarity, or reliability. When in doubt, delete the layer and write plain Java.
