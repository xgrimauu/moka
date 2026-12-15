package main

const junitRunnerCacheScope = "scope:junit-runner-v1"

func junitRunnerSources() []sourceFile {
	return []sourceFile{
		{
			RelPath: "__MokaJUnitRunner.java",
			Bytes:   []byte(junitRunnerJavaSource),
		},
	}
}

const junitRunnerJavaSource = `import java.io.PrintStream;
import java.util.ArrayList;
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

public final class __MokaJUnitRunner {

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
        final List<__MokaResult> results = new ArrayList<__MokaResult>();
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
                    results.add(new __MokaResult(target[0], target[1], "skip", 0L, reason, null, null));
                    if (!jsonMode) {
                        String suffix = (reason == null || reason.isEmpty()) ? "" : " (" + reason + ")";
                        output.println("SKIP " + target[0] + "#" + target[1] + suffix);
                    }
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
                Throwable caught = null;
                String errorText = null;
                List<String> stack = null;
                String location = null;
                if (status == TestExecutionResult.Status.ABORTED) {
                    Throwable cause = result.getThrowable().orElse(null);
                    errorText = cause == null ? "aborted" : formatError(cause);
                } else if (status != TestExecutionResult.Status.SUCCESSFUL) {
                    caught = result.getThrowable().orElse(new AssertionError("Test failed without exception"));
                    errorText = formatError(caught);
                    stack = filterStack(caught, true);
                    location = findLocation(caught, target[0], true);
                }

                synchronized (counts) {
                    totalNanos[0] += elapsed;
                    if (status == TestExecutionResult.Status.SUCCESSFUL) {
                        counts[0]++;
                        results.add(new __MokaResult(target[0], target[1], "pass", elapsed, null, null, null));
                        if (!jsonMode) {
                            output.println("PASS " + target[0] + "#" + target[1] + " (" + formatMs(elapsed) + ")");
                        }
                    } else if (status == TestExecutionResult.Status.ABORTED) {
                        counts[2]++;
                        results.add(new __MokaResult(target[0], target[1], "skip", elapsed, errorText, null, null));
                        if (!jsonMode) {
                            output.println("SKIP " + target[0] + "#" + target[1] + " (" + errorText + ")");
                        }
                    } else {
                        counts[1]++;
                        results.add(new __MokaResult(target[0], target[1], "fail", elapsed, errorText, location, stack));
                        if (!jsonMode) {
                            printFailure(output, target[0], target[1], elapsed, errorText, stack, caught);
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
            System.err.println("moka test: no tests matched filter \"" + activeFilter + "\"");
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

        printSummary(output, asJson, passed, failed, skipped, totalNanos[0], results);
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
` + testRunnerReportJava + "}\n"
