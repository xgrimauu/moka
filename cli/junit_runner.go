package main

const junitRunnerCacheScope = "scope:junit-runner-v1"

func junitRunnerSources() []sourceFile {
	return []sourceFile{
		{
			RelPath: "__JaJUnitRunner.java",
			Bytes:   []byte(junitRunnerJavaSource),
		},
	}
}

const junitRunnerJavaSource = `import java.io.PrintStream;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Optional;
import java.util.concurrent.ConcurrentHashMap;
import org.junit.platform.engine.FilterResult;
import org.junit.platform.engine.TestDescriptor;
import org.junit.platform.engine.TestExecutionResult;
import org.junit.platform.engine.TestSource;
import org.junit.platform.engine.discovery.DiscoverySelectors;
import org.junit.platform.engine.support.descriptor.ClassSource;
import org.junit.platform.engine.support.descriptor.MethodSource;
import org.junit.platform.launcher.Launcher;
import org.junit.platform.launcher.LauncherDiscoveryRequest;
import org.junit.platform.launcher.PostDiscoveryFilter;
import org.junit.platform.launcher.TestExecutionListener;
import org.junit.platform.launcher.TestIdentifier;
import org.junit.platform.launcher.TestPlan;
import org.junit.platform.launcher.core.LauncherDiscoveryRequestBuilder;
import org.junit.platform.launcher.core.LauncherFactory;

public final class __JaJUnitRunner {

    private static final class __JaResult {
        final String className;
        final String methodName;
        final String status;
        final long durationNanos;
        final String error;
        final String location;
        final List<String> stack;

        __JaResult(
                String className,
                String methodName,
                String status,
                long durationNanos,
                String error,
                String location,
                List<String> stack) {
            this.className = className;
            this.methodName = methodName;
            this.status = status;
            this.durationNanos = durationNanos;
            this.error = error;
            this.location = location;
            this.stack = stack;
        }
    }

    public static void main(String[] args) {
        boolean asJson = false;
        boolean allowEmptyFilter = false;
        String filter = "";
        List<String> classNames = new ArrayList<String>();

        boolean afterSeparator = false;
        for (int i = 0; i < args.length; i++) {
            String arg = args[i];
            if (!afterSeparator && "--".equals(arg)) {
                afterSeparator = true;
                continue;
            }
            if (!afterSeparator && "--json".equals(arg)) {
                asJson = true;
            } else if (!afterSeparator && "--allow-empty-filter".equals(arg)) {
                allowEmptyFilter = true;
            } else if (!afterSeparator && "--filter".equals(arg) && i + 1 < args.length) {
                filter = args[++i];
            } else {
                classNames.add(arg);
            }
        }

        PrintStream output = System.out;
        if (asJson) {
            System.setOut(System.err);
        }

        LauncherDiscoveryRequestBuilder requestBuilder = LauncherDiscoveryRequestBuilder.request();
        for (int i = 0; i < classNames.size(); i++) {
            requestBuilder.selectors(DiscoverySelectors.selectClass(classNames.get(i)));
        }

        final String activeFilter = filter;
        if (!activeFilter.isEmpty()) {
            requestBuilder.filters(new PostDiscoveryFilter() {
                @Override
                public FilterResult apply(TestDescriptor descriptor) {
                    return filterDescriptor(descriptor, activeFilter);
                }
            });
        }

        LauncherDiscoveryRequest discoveryRequest = requestBuilder.build();
        Launcher launcher = LauncherFactory.create();

        final ConcurrentHashMap<String, Long> startTimes = new ConcurrentHashMap<String, Long>();
        final List<__JaResult> results = Collections.synchronizedList(new ArrayList<__JaResult>());
        final int[] counts = new int[3]; // 0=passed, 1=failed, 2=skipped
        final long[] totalNanos = new long[1];
        final TestPlan[] currentPlan = new TestPlan[1];
        final boolean jsonMode = asJson;

        TestExecutionListener listener = new TestExecutionListener() {
            @Override
            public void testPlanExecutionStarted(TestPlan testPlan) {
                currentPlan[0] = testPlan;
            }

            @Override
            public void executionStarted(TestIdentifier testIdentifier) {
                startTimes.put(testIdentifier.getUniqueId(), Long.valueOf(System.nanoTime()));
            }

            @Override
            public void executionSkipped(TestIdentifier testIdentifier, String reason) {
                if (!testIdentifier.isTest() && !hasMethodSource(testIdentifier)) {
                    return;
                }
                String[] target = resolveTarget(currentPlan[0], testIdentifier);
                synchronized (counts) {
                    counts[2]++;
                }
                results.add(new __JaResult(target[0], target[1], "skip", 0L, reason, null, null));
                if (!jsonMode) {
                    String suffix = (reason == null || reason.isEmpty()) ? "" : " (" + reason + ")";
                    output.println("SKIP " + target[0] + "#" + target[1] + suffix);
                }
            }

            @Override
            public void executionFinished(TestIdentifier testIdentifier, TestExecutionResult result) {
                Long start = startTimes.remove(testIdentifier.getUniqueId());
                long elapsed = start == null ? 0L : Math.max(0L, System.nanoTime() - start.longValue());

                boolean isLeafTest = testIdentifier.isTest();
                TestExecutionResult.Status status = result.getStatus();
                if (!isLeafTest && status != TestExecutionResult.Status.FAILED) {
                    return;
                }

                String[] target = resolveTarget(currentPlan[0], testIdentifier);
                synchronized (counts) {
                    totalNanos[0] += elapsed;
                }

                if (status == TestExecutionResult.Status.SUCCESSFUL) {
                    synchronized (counts) {
                        counts[0]++;
                    }
                    results.add(new __JaResult(target[0], target[1], "pass", elapsed, null, null, null));
                    if (!jsonMode) {
                        output.println("PASS " + target[0] + "#" + target[1] + " (" + formatMs(elapsed) + ")");
                    }
                } else if (status == TestExecutionResult.Status.ABORTED) {
                    synchronized (counts) {
                        counts[2]++;
                    }
                    Throwable cause = result.getThrowable().orElse(null);
                    String reason = cause == null ? "aborted" : formatError(cause);
                    results.add(new __JaResult(target[0], target[1], "skip", elapsed, reason, null, null));
                    if (!jsonMode) {
                        output.println("SKIP " + target[0] + "#" + target[1] + " (" + reason + ")");
                    }
                } else {
                    synchronized (counts) {
                        counts[1]++;
                    }
                    Throwable caught = result.getThrowable().orElse(new AssertionError("Test failed without exception"));
                    String errorText = formatError(caught);
                    List<String> stack = filterStack(caught);
                    String location = findLocation(caught, target[0]);
                    results.add(new __JaResult(target[0], target[1], "fail", elapsed, errorText, location, stack));
                    if (!jsonMode) {
                        output.println("FAIL " + target[0] + "#" + target[1] + " (" + formatMs(elapsed) + "): " + errorText);
                        for (int j = 0; j < stack.size(); j++) {
                            output.println("    at " + stack.get(j));
                        }
                        Throwable cause = caught.getCause();
                        if (cause != null && cause != caught) {
                            output.println("    Caused by: " + formatError(cause));
                        }
                    }
                }
            }
        };

        launcher.registerTestExecutionListeners(listener);
        launcher.execute(discoveryRequest);

        int passed = counts[0];
        int failed = counts[1];
        int skipped = counts[2];

        if (!activeFilter.isEmpty() && !allowEmptyFilter && passed == 0 && failed == 0 && skipped == 0) {
            System.err.println("ja test: no tests matched filter \"" + activeFilter + "\"");
            System.exit(1);
            return;
        }
        if (allowEmptyFilter && passed == 0 && failed == 0 && skipped == 0) {
            if (asJson) {
                output.println(formatJson(0, 0, 0, 0L, results));
                output.flush();
            }
            return;
        }

        if (asJson) {
            output.println(formatJson(passed, failed, skipped, totalNanos[0], results));
        } else {
            output.println();
            if (skipped > 0) {
                output.println(passed + " passed, " + failed + " failed, " + skipped + " skipped (" + formatMs(totalNanos[0]) + ")");
            } else {
                output.println(passed + " passed, " + failed + " failed (" + formatMs(totalNanos[0]) + ")");
            }
        }
        output.flush();
        if (failed > 0) {
            System.exit(1);
        }
    }

    private static FilterResult filterDescriptor(TestDescriptor descriptor, String filter) {
        Optional<TestSource> sourceOpt = descriptor.getSource();
        if (sourceOpt.isPresent() && sourceOpt.get() instanceof MethodSource) {
            MethodSource methodSource = (MethodSource) sourceOpt.get();
            if (matchesTarget(methodSource.getClassName(), methodSource.getMethodName(), descriptor.getDisplayName(), filter)) {
                return FilterResult.included("matched");
            }
            return FilterResult.excluded("filtered");
        }
        if (descriptor.isContainer()) {
            return FilterResult.included("container");
        }
        String className = findEnclosingClassName(descriptor);
        if (matchesTarget(className, descriptor.getDisplayName(), descriptor.getDisplayName(), filter)) {
            return FilterResult.included("matched");
        }
        return FilterResult.excluded("filtered");
    }

    private static String findEnclosingClassName(TestDescriptor descriptor) {
        Optional<TestDescriptor> current = Optional.of(descriptor);
        while (current.isPresent()) {
            Optional<TestSource> source = current.get().getSource();
            if (source.isPresent()) {
                if (source.get() instanceof MethodSource) {
                    return ((MethodSource) source.get()).getClassName();
                }
                if (source.get() instanceof ClassSource) {
                    return ((ClassSource) source.get()).getClassName();
                }
            }
            current = current.get().getParent();
        }
        return "";
    }

    private static boolean matchesTarget(String className, String methodName, String displayName, String filter) {
        if (filter == null || filter.isEmpty()) {
            return true;
        }
        String dotClass = className.replace('$', '.');
        return (className + "#" + methodName).contains(filter)
                || (className + "." + methodName).contains(filter)
                || (dotClass + "#" + methodName).contains(filter)
                || (dotClass + "." + methodName).contains(filter)
                || (className + "#" + displayName).contains(filter)
                || displayName.contains(filter);
    }

    private static boolean hasMethodSource(TestIdentifier identifier) {
        Optional<TestSource> source = identifier.getSource();
        return source.isPresent() && source.get() instanceof MethodSource;
    }

    private static String[] resolveTarget(TestPlan plan, TestIdentifier identifier) {
        String displayName = identifier.getDisplayName();
        Optional<TestSource> source = identifier.getSource();
        if (source.isPresent() && source.get() instanceof MethodSource) {
            MethodSource methodSource = (MethodSource) source.get();
            String methodName = methodSource.getMethodName();
            if (displayName != null
                    && !displayName.equals(methodName)
                    && !displayName.equals(methodName + "()")
                    && !displayName.startsWith(methodName + "(")) {
                methodName = methodName + " " + displayName;
            }
            return new String[] { methodSource.getClassName(), methodName };
        }
        if (source.isPresent() && source.get() instanceof ClassSource) {
            ClassSource classSource = (ClassSource) source.get();
            return new String[] { classSource.getClassName(), displayName != null ? displayName : "<class>" };
        }

        String className = "";
        String methodPrefix = null;
        if (plan != null) {
            Optional<TestIdentifier> parent = plan.getParent(identifier);
            while (parent.isPresent()) {
                Optional<TestSource> parentSource = parent.get().getSource();
                if (parentSource.isPresent()) {
                    if (parentSource.get() instanceof MethodSource) {
                        MethodSource methodSource = (MethodSource) parentSource.get();
                        className = methodSource.getClassName();
                        methodPrefix = methodSource.getMethodName();
                        break;
                    }
                    if (parentSource.get() instanceof ClassSource) {
                        className = ((ClassSource) parentSource.get()).getClassName();
                        break;
                    }
                }
                parent = plan.getParent(parent.get());
            }
        }
        if (className.isEmpty()) {
            className = identifier.getUniqueId();
        }
        String label = displayName == null ? "test" : displayName;
        if (methodPrefix != null && !label.startsWith(methodPrefix)) {
            label = methodPrefix + " " + label;
        }
        return new String[] { className, label };
    }

    private static String formatError(Throwable throwable) {
        String message = throwable.getMessage();
        if (message == null || message.isEmpty()) {
            return throwable.getClass().getName();
        }
        return throwable.getClass().getName() + ": " + message;
    }

    private static boolean isRunnerFrame(String className) {
        return "__JaJUnitRunner".equals(className)
                || className.startsWith("__JaJUnitRunner$")
                || className.startsWith("org.junit.platform.")
                || className.startsWith("org.junit.jupiter.engine.")
                || className.startsWith("org.junit.jupiter.api.Assertion")
                || className.startsWith("org.junit.jupiter.api.Assertions")
                || className.startsWith("jdk.internal.reflect.")
                || className.startsWith("java.lang.reflect.");
    }

    private static List<String> filterStack(Throwable throwable) {
        StackTraceElement[] stackTrace = throwable.getStackTrace();
        List<String> filteredFrames = new ArrayList<String>();
        for (int i = 0; i < stackTrace.length && filteredFrames.size() < 12; i++) {
            StackTraceElement stackFrame = stackTrace[i];
            if (isRunnerFrame(stackFrame.getClassName())) {
                continue;
            }
            filteredFrames.add(stackFrame.toString());
        }
        return filteredFrames;
    }

    private static String findLocation(Throwable throwable, String testClass) {
        StackTraceElement[] stackTrace = throwable.getStackTrace();
        String fallback = null;
        for (int i = 0; i < stackTrace.length; i++) {
            StackTraceElement stackFrame = stackTrace[i];
            if (isRunnerFrame(stackFrame.getClassName())) {
                continue;
            }
            String fileName = stackFrame.getFileName();
            int lineNumber = stackFrame.getLineNumber();
            if (fileName != null && lineNumber > 0) {
                String location = fileName + ":" + lineNumber;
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

    private static String formatMs(long nanos) {
        if (nanos < 1000000L) {
            long hundredths = (nanos + 5000L) / 10000L;
            return (hundredths / 100L) + "." + twoDigits(hundredths % 100L) + "ms";
        }
        long tenths = (nanos + 50000L) / 100000L;
        return (tenths / 10L) + "." + (tenths % 10L) + "ms";
    }

    private static String formatDecimal2(long nanos) {
        long hundredths = (nanos + 5000L) / 10000L;
        return (hundredths / 100L) + "." + twoDigits(hundredths % 100L);
    }

    private static String twoDigits(long value) {
        return value < 10L ? "0" + value : Long.toString(value);
    }

    private static String formatJson(int passed, int failed, int skipped, long totalNanos, List<__JaResult> results) {
        StringBuilder builder = new StringBuilder();
        builder.append("{\n");
        builder.append("  \"passed\": ").append(passed).append(",\n");
        builder.append("  \"failed\": ").append(failed).append(",\n");
        if (skipped > 0) {
            builder.append("  \"skipped\": ").append(skipped).append(",\n");
        }
        builder.append("  \"duration_ms\": ").append(formatDecimal2(totalNanos)).append(",\n");
        builder.append("  \"tests\": [");
        for (int i = 0; i < results.size(); i++) {
            __JaResult result = results.get(i);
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

    private static String jsonString(String text) {
        if (text == null) {
            return "null";
        }
        StringBuilder builder = new StringBuilder(text.length() + 2);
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
                        final String hexDigits = "0123456789abcdef";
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
}
`
