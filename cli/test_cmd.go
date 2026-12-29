package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const testRunnerCacheScope = "scope:test-runner-v1"

const invalidThreadCount = "must be a whole number from 1 to 2147483647"

type threadCountFlag int

func (count *threadCountFlag) String() string {
	if *count == 0 {
		return ""
	}
	return strconv.Itoa(int(*count))
}

func (count *threadCountFlag) Set(value string) error {
	parsed, err := strconv.ParseInt(value, 10, 32)
	if err != nil || parsed < 1 {
		return errors.New(invalidThreadCount)
	}
	*count = threadCountFlag(parsed)
	return nil
}

func cmdTest(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	totalStart := time.Now()
	reordered := reorderFlags(args, "filter", "release", "jvm-arg", "threads")

	flagSet := commandFlags("test", stderr)

	var compileOptions CompileOptions
	var filter string
	var asJSON bool
	var showTiming bool
	var jvmArgs stringSliceFlag
	var threads threadCountFlag

	flagSet.StringVar(&filter, "filter", "", "match a `substring` of Class, method, or Class#method")
	flagSet.Var(&threads, "threads", "run void test*() tests on `N` threads (default: [test] threads in moka.toml, or one per processor)")
	flagSet.BoolVar(&asJSON, "json", false, "output test results as JSON")
	flagSet.StringVar(&compileOptions.Release, "release", "", "target Java release `version`")
	flagSet.BoolVar(&compileOptions.EnablePreview, "enable-preview", false, "enable preview features")
	flagSet.Var(&jvmArgs, "jvm-arg", "extra JVM `argument` (repeatable)")
	flagSet.BoolVar(&compileOptions.NoCache, "no-cache", false, "bypass build cache")
	flagSet.BoolVar(&compileOptions.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	flagSet.BoolVar(&showTiming, "timing", false, "print timings")

	if err := flagSet.Parse(reordered); err != nil {
		return flagExitCode(flagSet, stdout, err)
	}

	positionalArgs := flagSet.Args()
	if len(positionalArgs) > 1 {
		fmt.Fprintln(stderr, "moka test: expected at most one project directory")
		return 2
	}
	projectDir := "."
	if len(positionalArgs) == 1 {
		projectDir = positionalArgs[0]
	}
	if !isExistingDir(projectDir) {
		fmt.Fprintf(stderr, "moka test: %s is not a directory\n", projectDir)
		return 1
	}

	testSources, hasTestSources, err := collectTestSources(projectDir)
	if err != nil {
		fmt.Fprintf(stderr, "moka test: %v\n", err)
		return 1
	}
	if !hasTestSources {
		writeNoTestsOutput(stdout, asJSON)
		return 0
	}

	cacheDir, jdk, err := resolveToolchain()
	if err != nil {
		fmt.Fprintf(stderr, "moka test: %v\n", err)
		return 1
	}

	manifest, deps, depsDuration, err := loadProjectDeps(jdk, cacheDir, projectDir, &compileOptions, nil)
	if err != nil {
		printCompileError(stderr, "test", err)
		return 1
	}
	if manifest != nil && manifest.NativeAccess {
		jvmArgs = append(jvmArgs, enableNativeAccessArg)
	}
	if threads == 0 && manifest != nil && manifest.Test.Threads != nil {
		threads = threadCountFlag(*manifest.Test.Threads)
	}

	mainSources, label, hasMain, err := collectMainSourcesIfPresent(projectDir)
	if err != nil {
		fmt.Fprintf(stderr, "moka test: %v\n", err)
		return 1
	}

	var mainResult CompileResult
	if hasMain {
		mainResult, err = compileSourcesWithInputs(jdk, cacheDir, label, mainSources, compileOptions, deps.BuildInputs(), true)
		if err != nil {
			printCompileError(stderr, "test", err)
			return 1
		}
		if strings.TrimSpace(mainResult.Diagnostics) != "" {
			fmt.Fprint(stderr, mainResult.Diagnostics)
		}
	}

	testInputs := testBuildInputs(deps, hasMain, mainResult.ClassesDir, mainResult.BuildKey)

	testResult, err := compileSourcesWithInputs(jdk, cacheDir, testCompileLabel(label), testSources, compileOptions, testInputs, false)
	if err != nil {
		printCompileError(stderr, "test", err)
		return 1
	}
	if strings.TrimSpace(testResult.Diagnostics) != "" {
		fmt.Fprint(stderr, testResult.Diagnostics)
	}

	plainTests, junitClasses, err := discoverTests(testResult.ClassesDir)
	if err != nil {
		fmt.Fprintf(stderr, "moka test: inspect compiled test classes: %v\n", err)
		return 1
	}
	if len(plainTests) == 0 && len(junitClasses) == 0 {
		writeNoTestsOutput(stdout, asJSON)
		return 0
	}

	baseRunClasspath := []string{testResult.ClassesDir}
	if testResourcesDir := projectResourcesDir(projectDir, "test"); testResourcesDir != "" {
		baseRunClasspath = append(baseRunClasspath, testResourcesDir)
	}
	if hasMain {
		baseRunClasspath = append(baseRunClasspath, mainResult.ClassesDir)
	}
	if mainResourcesDir := projectResourcesDir(projectDir, "main"); mainResourcesDir != "" {
		baseRunClasspath = append(baseRunClasspath, mainResourcesDir)
	}
	baseRunClasspath = append(baseRunClasspath, deps.TestClasspaths()...)
	baseRunClasspath = append(baseRunClasspath, deps.Classpaths()...)

	runPlain := len(plainTests) > 0
	runJUnit := len(junitClasses) > 0
	if runPlain && filter != "" {
		matchedPlain := 0
		for _, testCase := range plainTests {
			if matchesTestFilter(testCase, filter) {
				matchedPlain++
			}
		}
		if matchedPlain == 0 {
			if !runJUnit {
				fmt.Fprintf(stderr, "moka test: no tests matched filter %q\n", filter)
				return 1
			}
			runPlain = false
		}
	}

	var runnerDuration time.Duration
	var runnerLabel string
	var runDuration time.Duration
	exitCode := 0

	var junitOutBuf, plainOutBuf bytes.Buffer
	mergeJSON := asJSON && runJUnit && runPlain

	runRunner := func(name string, sources []sourceFile, inputs BuildInputs, mainClass string, extraArgs []string, targetStdout io.Writer) bool {
		result, compileErr := compileSourcesWithInputs(jdk, cacheDir, name, sources, compileOptions, inputs, false)
		if compileErr != nil {
			printCompileError(stderr, "test", compileErr)
			return false
		}
		runnerDuration += result.Duration
		if runnerLabel == "" {
			runnerLabel = compileModeLabel(result)
		} else {
			runnerLabel += "+" + compileModeLabel(result)
		}

		runCP := append([]string{result.ClassesDir}, baseRunClasspath...)
		javaArgs := buildTestJVMArgs(compileOptions, jvmArgs, runCP, mainClass, asJSON, filter)
		javaArgs = append(javaArgs, extraArgs...)

		start := time.Now()
		code, execErr := execJava(jdk.Java, javaArgs, stdin, targetStdout, stderr)
		runDuration += time.Since(start)
		if execErr != nil {
			fmt.Fprintf(stderr, "moka test: %v\n", execErr)
			return false
		}
		if code != 0 {
			exitCode = code
		}
		return true
	}

	if runJUnit {
		if !classpathHasClass(baseRunClasspath, "org/junit/platform/launcher/core/LauncherFactory.class") {
			fmt.Fprintln(stderr, "moka test: found JUnit 5 tests in src/test, but org.junit.platform:junit-platform-launcher is missing from the test classpath; add org.junit.jupiter:junit-jupiter to [test.maven]")
			return 1
		}

		junitRunnerCP, junitRunnerTokens := junitRunnerBuildDeps(deps)
		junitRunnerInputs := BuildInputs{
			Classpath:       junitRunnerCP,
			ClasspathTokens: append([]string{junitRunnerCacheScope}, junitRunnerTokens...),
		}
		var extraArgs []string
		if runPlain {
			extraArgs = append(extraArgs, "--allow-empty-filter")
		}
		extraArgs = append(extraArgs, "--")
		extraArgs = append(extraArgs, junitClasses...)
		targetStdout := stdout
		if mergeJSON {
			targetStdout = &junitOutBuf
		}
		if !runRunner("moka-junit-runner", junitRunnerSources(), junitRunnerInputs, "__MokaJUnitRunner", extraArgs, targetStdout) {
			return 1
		}
	}

	if runPlain {
		runnerInputs := BuildInputs{
			Classpath:       append([]string{testResult.ClassesDir}, testInputs.Classpath...),
			ClasspathTokens: []string{testRunnerCacheScope},
		}
		targetStdout := stdout
		if mergeJSON {
			targetStdout = &plainOutBuf
		}
		var extraArgs []string
		if threads > 0 {
			extraArgs = []string{"--threads", threads.String()}
		}
		if !runRunner("moka-test-runner", generateTestRunnerSources(plainTests), runnerInputs, "__MokaTestRunner", extraArgs, targetStdout) {
			return 1
		}
	}

	if mergeJSON {
		if mergeErr := writeMergedTestJSON(stdout, junitOutBuf.Bytes(), plainOutBuf.Bytes()); mergeErr != nil {
			fmt.Fprintf(stderr, "moka test: merge json output: %v\n", mergeErr)
			return 1
		}
	}

	if showTiming {
		var parts []string
		if len(deps.AllEntries()) > 0 {
			parts = append(parts, fmt.Sprintf("deps %s (%d)", formatDuration(depsDuration), len(deps.AllEntries())))
		}
		if hasMain {
			parts = append(parts, fmt.Sprintf("main %s (%s)", formatDuration(mainResult.Duration), compileModeLabel(mainResult)))
		}
		parts = append(parts, fmt.Sprintf("test %s (%s)", formatDuration(testResult.Duration), compileModeLabel(testResult)))
		parts = append(parts, fmt.Sprintf("runner %s (%s)", formatDuration(runnerDuration), runnerLabel))
		parts = append(parts, fmt.Sprintf("run %s", formatDuration(runDuration)))
		parts = append(parts, fmt.Sprintf("total %s", formatDuration(time.Since(totalStart))))
		fmt.Fprintf(stderr, "moka: %s\n", strings.Join(parts, ", "))
	}

	return exitCode
}

func testCompileLabel(mainLabel string) string {
	return mainLabel + ":test"
}

func testBuildInputs(deps ResolvedDeps, hasMain bool, mainClassesDir, mainBuildKey string) BuildInputs {
	testInputs := BuildInputs{
		ClasspathTokens: []string{"scope:test"},
		ProcessorPath:   deps.ProcessorPaths(),
		ProcessorTokens: deps.ProcessorTokens(),
	}
	if hasMain {
		testInputs.Classpath = append(testInputs.Classpath, mainClassesDir)
		testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, "main:"+mainBuildKey)
	}
	testInputs.Classpath = append(testInputs.Classpath, deps.TestClasspaths()...)
	testInputs.Classpath = append(testInputs.Classpath, deps.Classpaths()...)
	testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, deps.TestCacheTokens()...)
	testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, deps.CacheTokens()...)
	return testInputs
}

func buildTestJVMArgs(compileOptions CompileOptions, jvmArgs []string, classpath []string, mainClass string, asJSON bool, filter string) []string {
	javaArgs := make([]string, 0, len(jvmArgs)+10)
	javaArgs = append(javaArgs, "-ea")
	if compileOptions.EnablePreview {
		javaArgs = append(javaArgs, "--enable-preview")
	}
	javaArgs = append(javaArgs, jvmArgs...)
	javaArgs = append(javaArgs, "-cp", strings.Join(classpath, string(os.PathListSeparator)), mainClass)
	if asJSON {
		javaArgs = append(javaArgs, "--json")
	}
	if filter != "" {
		javaArgs = append(javaArgs, "--filter", filter)
	}
	return javaArgs
}

func junitRunnerBuildDeps(deps ResolvedDeps) (classpath []string, tokens []string) {
	seen := make(map[string]bool)
	appendJars := func(entries []DepInfo) {
		for _, entry := range entries {
			if entry.ClasspathEntry == "" || !strings.HasSuffix(entry.ClasspathEntry, ".jar") || seen[entry.ClasspathEntry] {
				continue
			}
			seen[entry.ClasspathEntry] = true
			classpath = append(classpath, entry.ClasspathEntry)
			if entry.CacheToken != "" {
				tokens = append(tokens, entry.CacheToken)
			}
		}
	}
	appendJars(deps.TestEntries)
	appendJars(deps.Entries)
	return classpath, tokens
}

func writeMergedTestJSON(stdout io.Writer, firstRaw, secondRaw []byte) error {
	type jsonReport struct {
		Passed     int               `json:"passed"`
		Failed     int               `json:"failed"`
		Skipped    int               `json:"skipped,omitempty"`
		DurationMs float64           `json:"duration_ms"`
		Tests      []json.RawMessage `json:"tests"`
	}
	var merged jsonReport
	for _, raw := range [][]byte{firstRaw, secondRaw} {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			continue
		}
		var part jsonReport
		if err := json.Unmarshal(trimmed, &part); err != nil {
			return err
		}
		merged.Passed += part.Passed
		merged.Failed += part.Failed
		merged.Skipped += part.Skipped
		merged.DurationMs += part.DurationMs
		merged.Tests = append(merged.Tests, part.Tests...)
	}
	if merged.Tests == nil {
		merged.Tests = []json.RawMessage{}
	}
	encoded, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(encoded))
	return err
}

func writeNoTestsOutput(stdout io.Writer, asJSON bool) {
	if asJSON {
		fmt.Fprintln(stdout, `{"passed":0,"failed":0,"duration_ms":0,"tests":[]}`)
		return
	}
	fmt.Fprintln(stdout, "no tests found in src/test")
}

func matchesTestFilter(testCase TestMethod, filter string) bool {
	if filter == "" {
		return true
	}
	return strings.Contains(testCase.ClassName+"#"+testCase.MethodName, filter) ||
		strings.Contains(testCase.ClassName+"."+testCase.MethodName, filter)
}

func generateTestRunnerSources(tests []TestMethod) []sourceFile {
	type bridgeCall struct {
		idx int
		tc  TestMethod
	}
	packageCalls := make(map[string][]bridgeCall)
	callExpressions := make([]string, len(tests))

	for i, testCase := range tests {
		if testCase.PackageName == "" {
			if testCase.IsStatic {
				callExpressions[i] = fmt.Sprintf("%s.%s()", testCase.SimpleName, testCase.MethodName)
			} else {
				callExpressions[i] = fmt.Sprintf("new %s().%s()", testCase.SimpleName, testCase.MethodName)
			}
		} else {
			calls := packageCalls[testCase.PackageName]
			methodIndex := len(calls)
			packageCalls[testCase.PackageName] = append(calls, bridgeCall{idx: methodIndex, tc: testCase})
			callExpressions[i] = fmt.Sprintf("%s.__MokaTestBridge.run%d()", testCase.PackageName, methodIndex)
		}
	}

	var files []sourceFile

	for _, packageName := range slices.Sorted(maps.Keys(packageCalls)) {
		var bridgeBuilder strings.Builder
		bridgeBuilder.WriteString("package ")
		bridgeBuilder.WriteString(packageName)
		bridgeBuilder.WriteString(";\n\npublic final class __MokaTestBridge {\n    private __MokaTestBridge() {}\n")
		for _, call := range packageCalls[packageName] {
			bridgeBuilder.WriteString(fmt.Sprintf("\n    public static void run%d() throws java.lang.Throwable {\n        ", call.idx))
			if call.tc.IsStatic {
				bridgeBuilder.WriteString(fmt.Sprintf("%s.%s();\n", call.tc.SimpleName, call.tc.MethodName))
			} else {
				bridgeBuilder.WriteString(fmt.Sprintf("new %s().%s();\n", call.tc.SimpleName, call.tc.MethodName))
			}
			bridgeBuilder.WriteString("    }\n")
		}
		bridgeBuilder.WriteString("}\n")
		relPath := strings.ReplaceAll(packageName, ".", "/") + "/__MokaTestBridge.java"
		files = append(files, sourceFile{
			RelPath: relPath,
			Bytes:   []byte(bridgeBuilder.String()),
		})
	}

	var runnerBuilder strings.Builder
	runnerBuilder.WriteString(`public final class __MokaTestRunner {
    @java.lang.FunctionalInterface
    private interface __MokaAction {
        void run() throws java.lang.Throwable;
    }

    private static final class __MokaCase {
        final java.lang.String className;
        final java.lang.String methodName;
        final __MokaAction action;
        long startNanos;
        long elapsedNanos;
        java.lang.Throwable failure;
        boolean finished;

        __MokaCase(java.lang.String className, java.lang.String methodName, __MokaAction action) {
            this.className = className;
            this.methodName = methodName;
            this.action = action;
        }

        void run() {
            long start = java.lang.System.nanoTime();
            java.lang.Throwable caught = null;
            try {
                action.run();
            } catch (java.lang.Throwable thrown) {
                caught = thrown;
            }
            long elapsed = java.lang.System.nanoTime() - start;
            synchronized (this) {
                startNanos = start;
                elapsedNanos = elapsed;
                failure = caught;
                finished = true;
                notifyAll();
            }
        }

        synchronized void await() {
            while (!finished) {
                try {
                    wait();
                } catch (java.lang.InterruptedException interruptedByATest) {
                    continue;
                }
            }
        }
    }

    private static final class __MokaWorker extends java.lang.Thread {
        private final java.util.Iterator<__MokaCase> remaining;

        __MokaWorker(java.lang.String name, java.util.Iterator<__MokaCase> remaining) {
            super(name);
            this.remaining = remaining;
        }

        @java.lang.Override
        public void run() {
            while (true) {
                __MokaCase testCase;
                synchronized (remaining) {
                    if (!remaining.hasNext()) {
                        return;
                    }
                    testCase = remaining.next();
                }
                testCase.run();
            }
        }
    }

    private static java.util.List<__MokaCase> __mokaCases() {
        java.util.List<__MokaCase> __mokaList = new java.util.ArrayList<__MokaCase>();
`)

	for i, testCase := range tests {
		runnerBuilder.WriteString(fmt.Sprintf("        __mokaList.add(new __MokaCase(%s, %s, () -> %s));\n",
			javaStringLiteral(testCase.ClassName),
			javaStringLiteral(testCase.MethodName),
			callExpressions[i],
		))
	}

	runnerBuilder.WriteString(`        return __mokaList;
    }

    public static void main(java.lang.String[] args) {
        boolean asJson = false;
        java.lang.String filter = "";
        int threads = java.lang.Runtime.getRuntime().availableProcessors();
        for (int i = 0; i < args.length; i++) {
            if ("--json".equals(args[i])) {
                asJson = true;
            } else if ("--filter".equals(args[i]) && i + 1 < args.length) {
                filter = args[++i];
            } else if ("--threads".equals(args[i]) && i + 1 < args.length) {
                threads = java.lang.Integer.parseInt(args[++i]);
            }
        }

        java.util.List<__MokaCase> cases = new java.util.ArrayList<__MokaCase>();
        for (__MokaCase testCase : __mokaCases()) {
            if (matchesFilter(testCase.className, testCase.methodName, filter)) {
                cases.add(testCase);
            }
        }
        threads = java.lang.Math.min(threads, cases.size());
        java.io.PrintStream output = java.lang.System.out;
        if (asJson) {
            java.lang.System.setOut(java.lang.System.err);
        }

        java.util.List<__MokaResult> results = new java.util.ArrayList<__MokaResult>();
        int passed = 0;
        int failed = 0;
        long testNanos = 0L;
        long firstStart = java.lang.Long.MAX_VALUE;
        long lastFinish = java.lang.Long.MIN_VALUE;

        if (threads > 1) {
            java.util.Iterator<__MokaCase> remaining = cases.iterator();
            for (int i = 1; i <= threads; i++) {
                new __MokaWorker("moka-test-" + i, remaining).start();
            }
        }

        for (int i = 0; i < cases.size(); i++) {
            __MokaCase testCase = cases.get(i);
            if (threads > 1) {
                testCase.await();
            } else {
                testCase.run();
            }
            long elapsed = testCase.elapsedNanos;
            java.lang.Throwable caught = testCase.failure;
            testNanos += elapsed;
            firstStart = java.lang.Math.min(firstStart, testCase.startNanos);
            lastFinish = java.lang.Math.max(lastFinish, testCase.startNanos + elapsed);

            if (caught == null) {
                passed++;
                results.add(new __MokaResult(testCase.className, testCase.methodName, "pass", elapsed, null, null, null));
                if (!asJson) {
                    output.println("PASS " + testCase.className + "#" + testCase.methodName + " (" + formatMs(elapsed) + ")");
                }
            } else {
                failed++;
                java.lang.String errorText = formatError(caught);
                java.util.List<java.lang.String> stack = filterStack(caught, false);
                java.lang.String location = findLocation(caught, testCase.className, false);
                results.add(new __MokaResult(testCase.className, testCase.methodName, "fail", elapsed, errorText, location, stack));
                if (!asJson) {
                    printFailure(output, testCase.className, testCase.methodName, elapsed, errorText, stack, caught);
                }
            }
        }

        printSummary(output, asJson, passed, failed, 0, threads > 1 ? lastFinish - firstStart : testNanos, results);
        if (failed > 0) {
            java.lang.System.exit(1);
        }
    }

    private static boolean matchesFilter(java.lang.String className, java.lang.String methodName, java.lang.String filter) {
        if (filter == null || filter.isEmpty()) {
            return true;
        }
        return (className + "#" + methodName).contains(filter) || (className + "." + methodName).contains(filter);
    }
`)
	runnerBuilder.WriteString(testRunnerReportJava)
	runnerBuilder.WriteString("}\n")

	files = append(files, sourceFile{
		RelPath: "__MokaTestRunner.java",
		Bytes:   []byte(runnerBuilder.String()),
	})
	sort.Slice(files, func(i, j int) bool {
		return files[i].RelPath < files[j].RelPath
	})
	return files
}

const testRunnerReportJava = `
    private static final class __MokaResult {
        final java.lang.String className;
        final java.lang.String methodName;
        final java.lang.String status;
        final long durationNanos;
        final java.lang.String error;
        final java.lang.String location;
        final java.util.List<java.lang.String> stack;

        __MokaResult(
                java.lang.String className,
                java.lang.String methodName,
                java.lang.String status,
                long durationNanos,
                java.lang.String error,
                java.lang.String location,
                java.util.List<java.lang.String> stack) {
            this.className = className;
            this.methodName = methodName;
            this.status = status;
            this.durationNanos = durationNanos;
            this.error = error;
            this.location = location;
            this.stack = stack;
        }
    }

    private static void printFailure(
            java.io.PrintStream output,
            java.lang.String className,
            java.lang.String methodName,
            long elapsedNanos,
            java.lang.String errorText,
            java.util.List<java.lang.String> stack,
            java.lang.Throwable caught) {
        output.println("FAIL " + className + "#" + methodName + " (" + formatMs(elapsedNanos) + "): " + errorText);
        for (int j = 0; j < stack.size(); j++) {
            output.println("    at " + stack.get(j));
        }
        java.lang.Throwable cause = caught.getCause();
        if (cause != null && cause != caught) {
            output.println("    Caused by: " + formatError(cause));
        }
    }

    private static void printSummary(
            java.io.PrintStream output,
            boolean asJson,
            int passed,
            int failed,
            int skipped,
            long totalNanos,
            java.util.List<__MokaResult> results) {
        if (asJson) {
            output.println(formatJson(passed, failed, skipped, totalNanos, results));
        } else {
            output.println();
            if (skipped > 0) {
                output.println(passed + " passed, " + failed + " failed, " + skipped + " skipped (" + formatMs(totalNanos) + ")");
            } else {
                output.println(passed + " passed, " + failed + " failed (" + formatMs(totalNanos) + ")");
            }
        }
        output.flush();
    }

    private static java.lang.String formatError(java.lang.Throwable throwable) {
        java.lang.String message = throwable.getMessage();
        if (message == null || message.isEmpty()) {
            return throwable.getClass().getName();
        }
        return throwable.getClass().getName() + ": " + message;
    }

    private static boolean isRunnerFrame(java.lang.String className, boolean junitMode) {
        if (junitMode) {
            return "__MokaJUnitRunner".equals(className)
                    || className.startsWith("__MokaJUnitRunner$")
                    || className.startsWith("org.junit.platform.")
                    || className.startsWith("org.junit.jupiter.engine.")
                    || className.startsWith("org.junit.jupiter.api.Assertion")
                    || className.startsWith("org.junit.jupiter.api.Assertions")
                    || className.startsWith("jdk.internal.reflect.")
                    || className.startsWith("java.lang.reflect.");
        }
        return "__MokaTestRunner".equals(className)
                || className.startsWith("__MokaTestRunner$")
                || "__MokaTestBridge".equals(className)
                || className.endsWith(".__MokaTestBridge");
    }

    private static java.util.List<java.lang.String> filterStack(java.lang.Throwable throwable, boolean junitMode) {
        java.lang.StackTraceElement[] stackTrace = throwable.getStackTrace();
        java.util.List<java.lang.String> filteredFrames = new java.util.ArrayList<java.lang.String>();
        for (int i = 0; i < stackTrace.length && filteredFrames.size() < 12; i++) {
            java.lang.StackTraceElement stackFrame = stackTrace[i];
            if (isRunnerFrame(stackFrame.getClassName(), junitMode)) {
                continue;
            }
            filteredFrames.add(stackFrame.toString());
        }
        return filteredFrames;
    }

    private static java.lang.String findLocation(java.lang.Throwable throwable, java.lang.String testClass, boolean junitMode) {
        java.lang.StackTraceElement[] stackTrace = throwable.getStackTrace();
        java.lang.String fallback = null;
        for (int i = 0; i < stackTrace.length; i++) {
            java.lang.StackTraceElement stackFrame = stackTrace[i];
            if (isRunnerFrame(stackFrame.getClassName(), junitMode)) {
                continue;
            }
            java.lang.String fileName = stackFrame.getFileName();
            int lineNumber = stackFrame.getLineNumber();
            if (fileName != null && lineNumber > 0) {
                java.lang.String location = fileName + ":" + lineNumber;
                if (stackFrame.getClassName().equals(testClass) || stackFrame.getClassName().startsWith(testClass + "$")) {
                    return location;
                }
                if (fallback == null) {
                    fallback = location;
                }
            }
        }
        return fallback;
    }

    private static java.lang.String formatMs(long nanos) {
        java.lang.StringBuilder text = new java.lang.StringBuilder();
        if (nanos < 1000000L) {
            long hundredths = (nanos + 5000L) / 10000L;
            text.append(hundredths / 100L).append('.').append(twoDigits(hundredths % 100L));
        } else {
            long tenths = (nanos + 50000L) / 100000L;
            text.append(tenths / 10L).append('.').append(tenths % 10L);
        }
        return text.append("ms").toString();
    }

    private static java.lang.String formatDecimal2(long nanos) {
        long hundredths = (nanos + 5000L) / 10000L;
        return (hundredths / 100L) + "." + twoDigits(hundredths % 100L);
    }

    private static java.lang.String twoDigits(long value) {
        return value < 10L ? "0" + value : java.lang.Long.toString(value);
    }

    private static java.lang.String formatJson(int passed, int failed, int skipped, long totalNanos, java.util.List<__MokaResult> results) {
        java.lang.StringBuilder builder = new java.lang.StringBuilder();
        builder.append("{\n");
        builder.append("  \"passed\": ").append(passed).append(",\n");
        builder.append("  \"failed\": ").append(failed).append(",\n");
        if (skipped > 0) {
            builder.append("  \"skipped\": ").append(skipped).append(",\n");
        }
        builder.append("  \"duration_ms\": ").append(formatDecimal2(totalNanos)).append(",\n");
        builder.append("  \"tests\": [");
        for (int i = 0; i < results.size(); i++) {
            __MokaResult result = results.get(i);
            if (i > 0) {
                builder.append(",");
            }
            builder.append("\n    {\n");
            builder.append("      \"class\": ").append(jsonString(result.className)).append(",\n");
            builder.append("      \"method\": ").append(jsonString(result.methodName)).append(",\n");
            builder.append("      \"status\": ").append(jsonString(result.status)).append(",\n");
            builder.append("      \"duration_ms\": ").append(formatDecimal2(result.durationNanos));
            if ("fail".equals(result.status)) {
                builder.append(",\n      \"error\": ").append(jsonString(result.error));
                if (result.location != null) {
                    builder.append(",\n      \"location\": ").append(jsonString(result.location));
                }
                if (result.stack != null && !result.stack.isEmpty()) {
                    builder.append(",\n      \"stack\": [");
                    for (int j = 0; j < result.stack.size(); j++) {
                        if (j > 0) {
                            builder.append(", ");
                        }
                        builder.append(jsonString(result.stack.get(j)));
                    }
                    builder.append("]");
                }
            } else if ("skip".equals(result.status) && result.error != null && !result.error.isEmpty()) {
                builder.append(",\n      \"reason\": ").append(jsonString(result.error));
            }
            builder.append("\n    }");
        }
        if (!results.isEmpty()) {
            builder.append("\n  ");
        }
        builder.append("]\n}");
        return builder.toString();
    }

    private static java.lang.String jsonString(java.lang.String text) {
        if (text == null) {
            return "null";
        }
        java.lang.StringBuilder builder = new java.lang.StringBuilder(text.length() + 2);
        builder.append('"');
        for (int i = 0; i < text.length(); i++) {
            char character = text.charAt(i);
            switch (character) {
                case '"': builder.append("\\\""); break;
                case '\\': builder.append("\\\\"); break;
                case '\b': builder.append("\\b"); break;
                case '\f': builder.append("\\f"); break;
                case '\n': builder.append("\\n"); break;
                case '\r': builder.append("\\r"); break;
                case '\t': builder.append("\\t"); break;
                default:
                    if (character < 0x20) {
                        final java.lang.String hexDigits = "0123456789abcdef";
                        builder.append("\\u00");
                        builder.append(hexDigits.charAt((character >> 4) & 0xf));
                        builder.append(hexDigits.charAt(character & 0xf));
                    } else {
                        builder.append(character);
                    }
            }
        }
        builder.append('"');
        return builder.toString();
    }
`

func javaStringLiteral(value string) string {
	var builder strings.Builder
	builder.WriteByte('"')
	for _, character := range value {
		switch character {
		case '\\':
			builder.WriteString(`\\`)
		case '"':
			builder.WriteString(`\"`)
		case '\n':
			builder.WriteString(`\n`)
		case '\r':
			builder.WriteString(`\r`)
		case '\t':
			builder.WriteString(`\t`)
		default:
			builder.WriteRune(character)
		}
	}
	builder.WriteByte('"')
	return builder.String()
}
