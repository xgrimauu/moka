package main

import (
	"bytes"
	"encoding/json"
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

func cmdTest(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	totalStart := time.Now()
	reordered := reorderFlags(args, "filter", "release", "jvm-arg")

	flagSet := commandFlags("test", stderr)

	var compileOptions CompileOptions
	var filter string
	var asJSON bool
	var showTiming bool
	var jvmArgs stringSliceFlag

	flagSet.StringVar(&filter, "filter", "", "match a `substring` of Class, method, or Class#method")
	flagSet.BoolVar(&asJSON, "json", false, "output test results as JSON")
	flagSet.StringVar(&compileOptions.Release, "release", "", "target Java release `version`")
	flagSet.BoolVar(&compileOptions.EnablePreview, "enable-preview", false, "enable preview features")
	flagSet.Var(&jvmArgs, "jvm-arg", "extra JVM `argument` (repeatable)")
	flagSet.BoolVar(&compileOptions.NoCache, "no-cache", false, "bypass build cache")
	flagSet.BoolVar(&compileOptions.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	flagSet.BoolVar(&showTiming, "timing", false, "print build and test JVM phase timings to stderr")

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

	_, deps, depsDuration, err := loadProjectDeps(jdk, cacheDir, projectDir, &compileOptions, nil)
	if err != nil {
		printCompileError(stderr, "test", err)
		return 1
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

	testInputs := BuildInputs{
		ClasspathTokens: []string{"scope:test"},
		ProcessorPath:   deps.ProcessorPaths(),
		ProcessorTokens: deps.ProcessorTokens(),
	}
	if hasMain {
		testInputs.Classpath = append(testInputs.Classpath, mainResult.ClassesDir)
		testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, "main:"+mainResult.classpathToken(len(testInputs.ProcessorPath) > 0))
	}
	testInputs.Classpath = append(testInputs.Classpath, deps.TestClasspaths()...)
	testInputs.Classpath = append(testInputs.Classpath, deps.Classpaths()...)
	testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, deps.TestCacheTokens()...)
	testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, deps.CacheTokens()...)

	testResult, err := compileSourcesWithInputs(jdk, cacheDir, label+":test", testSources, compileOptions, testInputs, false)
	if err != nil {
		printCompileError(stderr, "test", err)
		return 1
	}
	if strings.TrimSpace(testResult.Diagnostics) != "" {
		fmt.Fprint(stderr, testResult.Diagnostics)
	}

	plainTests, junit, err := discoverTests(testResult.ClassesDir, filter)
	if err != nil {
		fmt.Fprintf(stderr, "moka test: inspect compiled test classes: %v\n", err)
		return 1
	}
	if len(plainTests) == 0 && len(junit.classes) == 0 {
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
	runJUnit := len(junit.classes) > 0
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

	runRunner := func(result CompileResult, mainClass string, extraArgs []string, targetStdout io.Writer) bool {
		runnerDuration += result.Duration
		if runnerLabel == "" {
			runnerLabel = compileModeLabel(result)
		} else {
			runnerLabel += "+" + compileModeLabel(result)
		}

		// System.exit(0) inside a test also exits the runner. Require a separate
		// completion byte from each JVM after it finishes reporting its results.
		done, err := os.CreateTemp(cacheDir, "test-complete-*")
		if err != nil {
			fmt.Fprintf(stderr, "moka test: %v\n", err)
			return false
		}
		defer os.Remove(done.Name())
		defer done.Close()
		runCP := append([]string{result.ClassesDir}, baseRunClasspath...)
		javaArgs := buildTestJVMArgs(compileOptions, jvmArgs, runCP, mainClass, done.Name(), asJSON, filter)
		start := time.Now()
		if showTiming {
			javaArgs = append(javaArgs, "--timing", strconv.FormatInt(start.UnixMilli(), 10))
		}
		javaArgs = append(javaArgs, extraArgs...)

		code, execErr := execJava(jdk.Java, javaArgs, stdin, targetStdout, stderr)
		runDuration += time.Since(start)
		if execErr != nil {
			fmt.Fprintf(stderr, "moka test: %v\n", execErr)
			return false
		}
		if code != 0 {
			exitCode = code
		} else {
			var marker [1]byte
			if _, err := done.Read(marker[:]); err != nil || marker[0] != 1 {
				fmt.Fprintln(stderr, "moka test: test runner did not complete (check for System.exit in tests)")
				return false
			}
		}
		return true
	}

	if runJUnit {
		// The launcher runs on Moka's JDK 25 and never links to project classes.
		// Reuse it across projects with different Java targets.
		options := CompileOptions{NoCache: compileOptions.NoCache, NoDaemon: compileOptions.NoDaemon}
		classpath, tokens := junitRunnerBuildDeps(deps)
		inputs := BuildInputs{
			Classpath:       classpath,
			ClasspathTokens: append([]string{junitRunnerCacheScope}, tokens...),
		}
		runner, err := compileSourcesWithInputs(jdk, cacheDir, "moka-junit-runner", junitRunnerSources(), options, inputs, false)
		if err != nil {
			// Only inspect dependency JARs when diagnosing a missing launcher.
			if !classpathHasClass(classpath, "org/junit/platform/launcher/core/LauncherFactory.class") {
				fmt.Fprintln(stderr, "moka test: found JUnit 5 tests in src/test, but org.junit.platform:junit-platform-launcher is missing from the test classpath; add org.junit.jupiter:junit-jupiter to [test.maven]")
			} else {
				printCompileError(stderr, "test", err)
			}
			return 1
		}
		var extraArgs []string
		if runPlain {
			extraArgs = append(extraArgs, "--allow-empty-filter")
		}
		for _, selector := range junit.selectors {
			extraArgs = append(extraArgs, "--select", selector)
		}
		for _, annotation := range junit.annotations {
			extraArgs = append(extraArgs, "--annotation", annotation)
		}
		extraArgs = append(extraArgs, "--")
		extraArgs = append(extraArgs, junit.classes...)
		targetStdout := stdout
		if mergeJSON {
			targetStdout = &junitOutBuf
		}
		if !runRunner(runner, "__MokaJUnitRunner", extraArgs, targetStdout) {
			return 1
		}
	}

	if runPlain {
		runnerInputs := BuildInputs{
			Classpath:       append([]string{testResult.ClassesDir}, testInputs.Classpath...),
			ClasspathTokens: []string{testRunnerCacheScope},
		}
		sources := generateTestRunnerSources(plainTests)
		runner, err := compileSourcesWithInputs(jdk, cacheDir, "moka-test-runner", sources, compileOptions, runnerInputs, false)
		if err != nil {
			printCompileError(stderr, "test", err)
			return 1
		}
		targetStdout := stdout
		if mergeJSON {
			targetStdout = &plainOutBuf
		}
		if !runRunner(runner, "__MokaTestRunner", nil, targetStdout) {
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

func buildTestJVMArgs(compileOptions CompileOptions, jvmArgs []string, classpath []string, mainClass, completionPath string, asJSON bool, filter string) []string {
	javaArgs := make([]string, 0, len(jvmArgs)+10)
	javaArgs = append(javaArgs, "-ea")
	if compileOptions.EnablePreview {
		javaArgs = append(javaArgs, "--enable-preview")
	}
	javaArgs = append(javaArgs, jvmArgs...)
	javaArgs = append(javaArgs, "-cp", strings.Join(classpath, string(os.PathListSeparator)), mainClass, completionPath)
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
    private static final class __MokaCase {
        final java.lang.String className;
        final java.lang.String methodName;

        __MokaCase(java.lang.String className, java.lang.String methodName) {
            this.className = className;
            this.methodName = methodName;
        }
    }

    private static __MokaCase[] cases() {
        return new __MokaCase[] {
`)

	for _, testCase := range tests {
		fmt.Fprintf(&runnerBuilder, "            new __MokaCase(%s, %s),\n",
			javaStringLiteral(testCase.ClassName), javaStringLiteral(testCase.MethodName))
	}

	// Dispatch by the same index as the case list. A lambda per case makes
	// the JVM link every test at startup, even when only one test is selected.
	// Keep the parameter from shadowing a package or unnamed-package class.
	index := "index"
	for slices.ContainsFunc(callExpressions, func(call string) bool { return strings.HasPrefix(call, index+".") }) {
		index += "_"
	}
	fmt.Fprintf(&runnerBuilder, `        };
    }

    private static void runCase(int %[1]s) throws java.lang.Throwable {
        switch (%[1]s) {
`, index)
	for i, call := range callExpressions {
		fmt.Fprintf(&runnerBuilder, "            case %d: %s; return;\n", i, call)
	}
	runnerBuilder.WriteString(`            default: throw new java.lang.AssertionError();
        }
    }

    public static void main(java.lang.String[] args) throws java.io.IOException {
        long entered = java.lang.System.currentTimeMillis();
        long launch = 0;
        boolean asJson = false;
        java.lang.String filter = "";
        for (int i = 1; i < args.length; i++) {
            if ("--json".equals(args[i])) {
                asJson = true;
            } else if ("--timing".equals(args[i])) {
                launch = java.lang.Long.parseLong(args[++i]);
            } else if ("--filter".equals(args[i]) && i + 1 < args.length) {
                filter = args[++i];
            }
        }

        java.io.PrintStream output = java.lang.System.out;
        if (asJson) {
            java.lang.System.setOut(java.lang.System.err);
        }

        java.util.List<__MokaResult> results = new java.util.ArrayList<__MokaResult>();
        int passed = 0;
        int failed = 0;
        long totalTestNanos = 0L;

        long execution = java.lang.System.nanoTime();
        __MokaCase[] cases = cases();
        for (int i = 0; i < cases.length; i++) {
            __MokaCase testCase = cases[i];
            if (!matchesFilter(testCase.className, testCase.methodName, filter)) {
                continue;
            }
            long start = java.lang.System.nanoTime();
            java.lang.Throwable caught = null;
            try {
                runCase(i);
            } catch (java.lang.Throwable failure) {
                caught = failure;
            }
            long elapsed = java.lang.System.nanoTime() - start;
            totalTestNanos += elapsed;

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

        long report = java.lang.System.nanoTime();
        printSummary(output, asJson, passed, failed, 0, totalTestNanos, results);
        if (launch != 0) {
            long end = java.lang.System.nanoTime();
            java.lang.System.err.println("moka: plain: startup " + (entered - launch)
                    + "ms, execution " + formatMs(report - execution) + ", report " + formatMs(end - report));
        }
        finish(args[0], output, failed);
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
    private static void finish(java.lang.String path, java.io.PrintStream output, int failed) throws java.io.IOException {
        if (failed > 0 || output.checkError()) {
            java.lang.System.exit(1);
        }
        try (java.io.FileOutputStream done = new java.io.FileOutputStream(path)) {
            done.write(1);
        }
    }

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
        if (nanos < 1000000L) {
            long hundredths = (nanos + 5000L) / 10000L;
            return (hundredths / 100L) + "." + twoDigits(hundredths % 100L) + "ms";
        }
        long tenths = (nanos + 50000L) / 100000L;
        return (tenths / 10L) + "." + (tenths % 10L) + "ms";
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
