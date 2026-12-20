# Testing in moka

`moka test` runs zero-dependency Stage 1 `void test*()` tests with zero runtime reflection and also runs JUnit 5 suites through `[test.maven]` without classpath scanning.

## Writing a test

Put test files under `src/test`. Any top-level concrete class with a zero-argument `void test*()` method runs automatically.

```java
package http;

class RouterTest {

    void testExactRouteMatches() {
        Router router = new Router();
        router.get("/health", req -> "ok");

        assert "ok".equals(router.dispatch("/health")) : "expected ok";
    }

    static void testStaticMethodAlsoRuns() {
        assert 2 + 2 == 4;
    }
}
```

Use Java's built-in `assert` keyword or throw any exception on failure. `moka test` always launches the test JVM with `-ea` enabled, so assertions are always active.

### Discovery rules

`moka` discovers tests by inspecting compiled `.class` files in `src/test`:

- Only classes compiled from `src/test` are scanned. Production classes in `src/main` are never treated as tests.
- The class must be a top-level concrete class. Interfaces, abstract classes, annotations, synthetic classes, `module-info.class`, and nested classes are skipped.
- The method name must start with `test`, take zero arguments, return `void`, and not be `private`, `abstract`, `synthetic`, or a bridge method.
- Package-private test classes and package-private test methods work the same way as `public` ones.
- Instance test methods require a non-private no-argument constructor. Static test methods work without one.
- Classes run in deterministic alphabetical order by full class name.

## How `moka test` works under the hood

1. `moka test` builds `src/main` first, then compiles `src/test` against the main classes and dependencies. Editing a test file skips recompiling `src/main`. When only a production method body changes, Moka can reuse compiled tests and run them against the updated classes. This also works for source dependencies and local JARs. Changes to signatures or inlined constants invalidate the test compilation. With annotation processors, Moka uses the full build and dependency hashes because processors can read class files directly.
2. After `src/test` compiles, `moka` parses the emitted `.class` files directly in Go to find matching `void test*()` methods. There is no classpath scanner and no reflection lookup at test startup.
3. `moka` generates `__MokaTestRunner.java` plus one small `__MokaTestBridge.java` in each test package for package-private access. The runner checks the filter and calls each selected method directly through a generated `switch`. This avoids creating a lambda for every test at startup. Editing test method bodies or changing `--filter` reuses the cached runner bytecode.
4. `moka` launches a fresh `java -ea` process for every run so static fields, system properties, and threads start clean.

## Test-only dependencies and resources

Use `[test.dependencies]` for libraries that should exist only during `moka test`:

```sh
moka add --test ../moka-arch
moka add --test github.com/xgrimauu/moka-arch@v0.2.0
```

This adds the entry to `[test.dependencies]` in `moka.toml` and pins remote Git packages by commit and SHA-256 under `[[test_git]]` in `moka.lock`. Test-only dependencies never enter `src/main`, `moka run`, `moka lint`, or `moka build` fat JARs.

For example, [moka-arch](https://github.com/xgrimauu/moka-arch) enforces hexagonal architecture rules in plain `void test*()` methods using Java 25's `java.lang.classfile` API:

```java
package app;

import arch.Arch;

class ArchitectureTest {

    private static final Arch ARCH = Arch.of(App.class);

    void testDomainHasNoFrameworkImports() {
        ARCH.classesIn("..domain..")
                .mustNotDependOn("..infra..", "org.springframework..")
                .check();
    }
}
```

Put test configuration files in `src/test/resources`. At test runtime, `src/test/resources` sits ahead of `src/main/resources` on the classpath so test resources override production ones.

## Filtering and output

Run the whole suite or match a substring of `ClassName#methodName`, `ClassName.methodName` or a JUnit display name:

```sh
moka test
moka test --filter RouterTest
moka test --filter RouterTest#testExactRouteMatches
moka test --timing
```

If `--filter` matches zero tests, `moka test` prints an error and exits with code 1. If a project has no test methods in `src/test`, `moka test` prints `no tests found in src/test` and exits with code 0.

Normal output prints one line per test plus a summary:

```text
PASS http.RouterTest#testExactRouteMatches (1.4ms)
PASS http.RouterTest#testStaticMethodAlsoRuns (0.08ms)

2 passed, 0 failed (1.5ms)
```

When a test fails, `moka test` prints the exception type and message, up to 12 stack frames with internal `__MokaTestRunner` and `__MokaTestBridge` frames stripped, and the immediate `Caused by` line if present. The command exits with code 1.

### JSON output for scripts and agents

Pass `--json` for machine-readable output:

```sh
moka test --json
```

```json
{
  "passed": 1,
  "failed": 1,
  "duration_ms": 2.14,
  "tests": [
    {
      "class": "http.RouterTest",
      "method": "testExactRouteMatches",
      "status": "pass",
      "duration_ms": 1.40
    },
    {
      "class": "http.RouterTest",
      "method": "testBrokenCase",
      "status": "fail",
      "duration_ms": 0.74,
      "error": "java.lang.AssertionError: expected 200",
      "location": "RouterTest.java:18",
      "stack": [
        "http.RouterTest.testBrokenCase(RouterTest.java:18)"
      ]
    }
  ]
}
```

In `--json` mode, `moka` redirects `System.out` from test code to `System.err` so standard output stays valid JSON even when a test prints logs.

## All `moka test` flags

| Flag | Purpose |
| --- | --- |
| `--filter <pattern>` | Match a substring of `Class#method`, `Class.method` or a JUnit display name |
| `--json` | Emit structured JSON results to standard output |
| `--timing` | Print build timings and the phases of each test JVM to standard error |
| `--jvm-arg <arg>` | Pass an extra flag to the test JVM, repeatable |
| `--release <N>` | Override the target Java release |
| `--enable-preview` | Enable Java preview features during compile and run |
| `--no-cache` | Bypass the build cache for this run |
| `--no-daemon` | Run `javac` directly instead of the persistent worker |

## Local test benchmarks

Measured locally on an Apple Silicon MacBook Pro with Temurin JDK 25.0.2 and a warm Gradle 9.7.1 daemon with `--configuration-cache`, comparing six identical hexagonal and controller return rules across Gradle with ArchUnit 1.5.1, `moka` with ArchUnit 1.5.1, and `moka` with [moka-arch](https://github.com/xgrimauu/moka-arch). See [docs/benchmarks.md](benchmarks.md) for the full benchmark breakdown.

| Metric | Gradle 9.7.1 and ArchUnit 1.5.1 | moka and ArchUnit 1.5.1 | moka and moka-arch | moka-arch over Gradle |
| --- | --- | --- | --- | --- |
| Unchanged rerun, warm daemons | 1,066.15 ms | 653.73 ms | 60.48 ms | 17.63x faster |
| Edit test, compile, and run 6 rules | 1,004.23 ms | 689.59 ms | 74.01 ms | 13.57x faster |
| In-JVM execution of all 6 rules | 408.00 ms | 454.91 ms | 24.45 ms | 16.69x faster |
| Test dependency footprint | 14 JARs, 6.36 MiB | 15 JARs, 6.20 MiB | 1 file, 18.98 KiB | 343.4x smaller |

## JUnit 5 support

`moka test` supports JUnit 5 out of the box through `[test.maven]` in `moka.toml`:

```sh
moka add --test org.junit.jupiter:junit-jupiter:5.11.4
```

This adds `org.junit.jupiter:junit-jupiter` under `[test.maven]` in `moka.toml` and pins its transitive artifacts under `[[test_maven]]` in `moka.lock`. Whenever `junit-jupiter-api` or `junit-platform-engine` is resolved, `moka` automatically resolves matching `junit-jupiter-engine` and `junit-platform-launcher` versions into `[[test_maven]]`. Test Maven JARs stay strictly excluded from `src/main`, `moka run`, `moka lint`, and production fat JARs.

### How JUnit 5 discovery stays fast

Instead of letting JUnit Platform scan every JAR on the classpath, `moka` inspects only the compiled `.class` files in `src/test` in Go:

- It recognizes `@Test`, `@ParameterizedTest`, `@RepeatedTest`, `@TestFactory`, `@TestTemplate`, `@Nested`, `@Suite`, `@Testable`, `@AnalyzeClasses`, and `@ArchTest`, plus inherited base test classes and custom meta-annotations declared inside `src/test`.
- For a filter like `RouterTest` or `RouterTest#testExactRouteMatches`, Moka narrows the classes sent to Jupiter and can select a single no-argument `@Test` method directly. JUnit still checks the substring against method and display names. For example, `RouterTest#testGet` also matches `RouterTest#testGetWithHeaders`.
- Moka asks JUnit to check custom annotations named in the test bytecode for display names and generators. Ambiguous class names, a custom default generator, `junit-platform.properties` or additional engines keep full discovery.
- The internal JUnit runner uses JDK 25. Changing the filter or the project's Java target reuses the runner when its dependencies stay the same. Your application and test classes still use the requested target.

### Reading test timings

```sh
moka test --filter RouterTest --json --timing
```

The JSON goes to stdout. Timing lines go to stderr. `run` covers the entire lifetime of the test JVMs, including shutdown. For each JUnit JVM:

- `startup` estimates the time from launching Java to entering the runner's `main` method.
- `init` covers request construction and launcher setup. `discovery` runs from the launcher call until JUnit starts the test plan. The class count shows how many candidates Moka sent to JUnit.
- `execution` measures wall time for the test plan, including callbacks and live output. `report` measures the final summary or JSON output. JSON `duration_ms` sums individual test times, which can overlap during parallel execution.

Plain Java tests report `startup`, `execution` and `report`. Mixed suites print a separate line for each JVM.

### Trying parallel JUnit execution

Moka leaves scheduling to JUnit. To try two concurrent classes with sequential methods in each, run:

```sh
moka test --timing \
  --jvm-arg=-Djunit.jupiter.execution.parallel.enabled=true \
  --jvm-arg=-Djunit.jupiter.execution.parallel.mode.classes.default=concurrent \
  --jvm-arg=-Djunit.jupiter.execution.parallel.mode.default=same_thread \
  --jvm-arg=-Djunit.jupiter.execution.parallel.config.strategy=fixed \
  --jvm-arg=-Djunit.jupiter.execution.parallel.config.fixed.parallelism=2 \
  --jvm-arg=-Djunit.jupiter.execution.parallel.config.fixed.max-pool-size=2
```

Compare repeated runs against sequential results before adopting this setting. Tests that change the default locale, system properties or shared clients can interfere with each other. JUnit worker threads can also change the daemon status inherited by threads a test creates.

### Local JUnit 5 benchmarks

Measured locally on an Apple Silicon MacBook Pro with Temurin JDK 25.0.2 and a warm Gradle 9.7.1 daemon with `--configuration-cache`, running 10 identical JUnit 5 tests (`@Test`, `@BeforeEach`, `@ParameterizedTest`, `@Nested`) on JUnit Jupiter 5.11.4:

| Metric | Gradle 9.7.1 and JUnit 5 | moka and JUnit 5 | moka and Stage 1 plain |
| --- | --- | --- | --- |
| Run tests with code unchanged, fresh test JVM | 907.6 ms | 233.5 ms, 3.89x faster | 36.4 ms, 24.95x faster |
| Edit 1 test file, compile, and run tests | 936.1 ms | 262.1 ms, 3.57x faster | 48.1 ms, 19.45x faster |
