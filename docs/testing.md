# Testing in ja

`ja test` runs zero-dependency Stage 1 `void test*()` tests with zero runtime reflection and also runs JUnit 5 suites through `[test.maven]` without classpath scanning.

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

Use Java's built-in `assert` keyword or throw any exception on failure. `ja test` always launches the test JVM with `-ea` enabled, so assertions are always active.

### Discovery rules

`ja` discovers tests by inspecting compiled `.class` files in `src/test`:

- Only classes compiled from `src/test` are scanned. Production classes in `src/main` are never treated as tests.
- The class must be a top-level concrete class. Interfaces, abstract classes, annotations, synthetic classes, `module-info.class`, and nested classes are skipped.
- The method name must start with `test`, take zero arguments, return `void`, and not be `private`, `abstract`, `synthetic`, or a bridge method.
- Package-private test classes and package-private test methods work the same way as `public` ones.
- Instance test methods require a non-private no-argument constructor. Static test methods work without one.
- Classes run in deterministic alphabetical order by full class name.

## How `ja test` works under the hood

1. `ja test` compiles `src/main` through the normal build cache first, then compiles `src/test` against the main classes, production dependencies, test dependencies, and annotation processors inside the warm `JaWorker`. Editing a test file skips recompiling `src/main`.
2. After `src/test` compiles, `ja` parses the emitted `.class` files directly in Go to find matching `void test*()` methods. There is no classpath scanner and no reflection lookup at test startup.
3. `ja` generates `__JaTestRunner.java` plus one small `__JaTestBridge.java` in each test package so package-private test classes and methods are invoked with plain Java calls. The generated runner compiles into its own cache entry, so editing test method bodies or passing a different `--filter` reuses the cached runner bytecode.
4. `ja` launches a fresh `java -ea` process for every run so static fields, system properties, and threads start clean.

## Test-only dependencies and resources

Use `[test.dependencies]` for libraries that should exist only during `ja test`:

```sh
ja add --test ../ja-arch
ja add --test github.com/xgrimauu/ja-arch@v0.1.0
```

This adds the entry to `[test.dependencies]` in `ja.toml` and pins remote Git packages by commit and SHA-256 under `[[test_git]]` in `ja.lock`. Test-only dependencies never enter `src/main`, `ja run`, `ja lint`, or `ja build` fat JARs.

For example, [ja-arch](https://github.com/xgrimauu/ja-arch) enforces hexagonal architecture rules in plain `void test*()` methods using Java 25's `java.lang.classfile` API:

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

Run the whole suite or filter by substring against `ClassName#methodName` or `ClassName.methodName`:

```sh
ja test
ja test --filter RouterTest
ja test --filter RouterTest#testExactRouteMatches
ja test --timing
```

If `--filter` matches zero tests, `ja test` prints an error and exits with code 1. If a project has no test methods in `src/test`, `ja test` prints `no tests found in src/test` and exits with code 0.

Normal output prints one line per test plus a summary:

```text
PASS http.RouterTest#testExactRouteMatches (1.4ms)
PASS http.RouterTest#testStaticMethodAlsoRuns (0.08ms)

2 passed, 0 failed (1.5ms)
```

When a test fails, `ja test` prints the exception type and message, up to 12 stack frames with internal `__JaTestRunner` and `__JaTestBridge` frames stripped, and the immediate `Caused by` line if present. The command exits with code 1.

### JSON output for scripts and agents

Pass `--json` for machine-readable output:

```sh
ja test --json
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

In `--json` mode, `ja` redirects `System.out` from test code to `System.err` so standard output stays valid JSON even when a test prints logs.

## All `ja test` flags

| Flag | Purpose |
| --- | --- |
| `--filter <pattern>` | Run only tests whose `Class#method` or `Class.method` contains `<pattern>` |
| `--json` | Emit structured JSON results to standard output |
| `--timing` | Print `deps`, `main`, `test`, `runner`, `run`, and `total` timings to standard error |
| `--jvm-arg <arg>` | Pass an extra flag to the test JVM, repeatable |
| `--release <N>` | Override the target Java release |
| `--enable-preview` | Enable Java preview features during compile and run |
| `--no-cache` | Bypass the build cache for this run |
| `--no-daemon` | Run `javac` directly instead of the persistent worker |

## Local test benchmarks

Measured locally on an Apple Silicon MacBook Pro with Temurin JDK 25.0.2 and a warm Gradle 9.7.1 daemon with `--configuration-cache`, comparing six identical hexagonal and controller return rules across Gradle with ArchUnit 1.5.1, `ja` with ArchUnit 1.5.1, and `ja` with [ja-arch](https://github.com/xgrimauu/ja-arch). See [docs/benchmarks.md](benchmarks.md) for the full benchmark breakdown.

| Metric | Gradle 9.7.1 and ArchUnit 1.5.1 | ja and ArchUnit 1.5.1 | ja and ja-arch | ja-arch over Gradle |
| --- | --- | --- | --- | --- |
| Unchanged rerun, warm daemons | 1,066.15 ms | 653.73 ms | 60.48 ms | 17.63x faster |
| Edit test, compile, and run 6 rules | 1,004.23 ms | 689.59 ms | 74.01 ms | 13.57x faster |
| In-JVM execution of all 6 rules | 408.00 ms | 454.91 ms | 24.45 ms | 16.69x faster |
| Test dependency footprint | 14 JARs, 6.36 MiB | 15 JARs, 6.20 MiB | 1 file, 18.98 KiB | 343.4x smaller |

## JUnit 5 support

`ja test` supports JUnit 5 out of the box through `[test.maven]` in `ja.toml`:

```sh
ja add --test org.junit.jupiter:junit-jupiter:5.11.4
```

This adds `org.junit.jupiter:junit-jupiter` under `[test.maven]` in `ja.toml` and pins its transitive artifacts under `[[test_maven]]` in `ja.lock`. Whenever `junit-jupiter-api` or `junit-platform-engine` is resolved, `ja` automatically resolves matching `junit-jupiter-engine` and `junit-platform-launcher` versions into `[[test_maven]]`. Test Maven JARs stay strictly excluded from `src/main`, `ja run`, `ja lint`, and production fat JARs.

### How JUnit 5 discovery stays fast

Instead of letting JUnit Platform scan every JAR on the classpath, `ja` inspects only the compiled `.class` files in `src/test` in Go:

- It recognizes `@Test`, `@ParameterizedTest`, `@RepeatedTest`, `@TestFactory`, `@TestTemplate`, `@Nested`, `@Suite`, `@Testable`, `@AnalyzeClasses`, and `@ArchTest`, plus inherited base test classes and custom meta-annotations declared inside `src/test`.
- It passes exact top-level test class names to a small cached `__JaJUnitRunner` using `DiscoverySelectors.selectClass(...)`. Because `__JaJUnitRunner` has no compile-time dependency on your source files, its compiled bytecode stays cached across edits to `src/main` and `src/test`.
- `--filter`, `--json`, `--jvm-arg`, and `--timing` work identically for JUnit 5 suites, plain Stage 1 suites, and mixed suites during migration.

### Local JUnit 5 benchmarks

Measured locally on an Apple Silicon MacBook Pro with Temurin JDK 25.0.2 and a warm Gradle 9.7.1 daemon with `--configuration-cache`, running 10 identical JUnit 5 tests (`@Test`, `@BeforeEach`, `@ParameterizedTest`, `@Nested`) on JUnit Jupiter 5.11.4:

| Metric | Gradle 9.7.1 and JUnit 5 | ja and JUnit 5 | ja and Stage 1 plain |
| --- | --- | --- | --- |
| Run tests with code unchanged, fresh test JVM | 907.6 ms | 233.5 ms, 3.89x faster | 36.4 ms, 24.95x faster |
| Edit 1 test file, compile, and run tests | 936.1 ms | 262.1 ms, 3.57x faster | 48.1 ms, 19.45x faster |
