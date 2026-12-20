package main

import (
	"maps"
	"slices"
	"strings"
)

const junitRunnerCacheScope = "scope:junit-runner-v1"
const junitDisplayName = "Lorg/junit/jupiter/api/DisplayName;"

// Recognize Class, Class#method and Class.method, with an optional package.
// Class files use modified UTF-8. Leave non-ASCII filters to JUnit.
func junitTarget(classes []string, filter string) (string, string) {
	for _, c := range filter {
		if c > 127 {
			return "", ""
		}
	}
	class, method, hasHash := strings.Cut(filter, "#")
	target, ambiguous := junitClass(classes, class)
	if hasHash || target != "" || ambiguous {
		return target, method
	}
	dot := strings.LastIndexByte(class, '.')
	if dot < 0 {
		return "", ""
	}
	target, _ = junitClass(classes, class[:dot])
	return target, class[dot+1:]
}

// A class-looking filter is still a substring search. Keep every other class
// that could match via a method, a display name, a nested or an inherited test.
func (tests *junitTests) narrow(filter string, infos map[string]classInfo, possible map[string]bool) {
	target, method := junitTarget(tests.classes, filter)
	if target == "" {
		return
	}

	simpleName := target[strings.LastIndexByte(target, '.')+1:]
	// Jupiter prints primitive names like "int", but bytecode stores "I".
	// A filter such as "in" can match both a class and a parameter type.
	if strings.Contains("boolean byte char double float int long short", simpleName) {
		return
	}
	annotations := make(map[string]bool)
	selectMethod := method != "" && !strings.Contains(target, filter) && infos[target].singleJUnitMethod(method)
	for name, info := range infos {
		if info.IsAnnotation {
			continue
		}
		collectCustomAnnotations(annotations, info.ClassAnnotations)
		collectCustomAnnotations(annotations, info.MethodAnnotations)
		if info.mayContainTestName(simpleName) {
			possible[name] = true
		}
		// Jupiter nested tests need @Nested (possibly via a composed
		// annotation). Anonymous helpers don't affect the enclosing test.
		if outer, _, nested := strings.Cut(name, "$"); nested && len(info.ClassAnnotations) > 0 {
			if possible[name] || info.SuperName != "java.lang.Object" {
				possible[outer] = true
			}
			if outer == target {
				selectMethod = false
			}
		}
	}
	for _, name := range tests.classes {
		if name == target && selectMethod {
			tests.selectors = append(tests.selectors, name+"#"+method)
		} else if mayMatchJUnitClass(name, infos, possible) {
			tests.selectors = append(tests.selectors, name)
		}
	}
	tests.annotations = slices.Sorted(maps.Keys(annotations))
}

func (info classInfo) mayContainTestName(name string) bool {
	if strings.Contains(info.BinaryName, name) || info.needsJUnitDiscovery() {
		return true
	}
	// Jupiter's default display name includes parameter types.
	for _, method := range info.AnnotatedMethods {
		if strings.Contains(method.name, name) || strings.Contains(method.descriptor, name) {
			return true
		}
	}
	return false
}

func mayMatchJUnitClass(name string, infos map[string]classInfo, possible map[string]bool) bool {
	for depth := 0; name != "java.lang.Object"; depth++ {
		info, known := infos[name]
		if !known || possible[name] || depth >= len(infos) {
			return true
		}
		name = info.SuperName
	}
	return false
}

func junitClass(classes []string, class string) (match string, ambiguous bool) {
	for _, name := range classes {
		if name == class || strings.HasSuffix(name, "."+class) {
			if match != "" {
				return "", true
			}
			match = name
		}
	}
	return match, false
}

func (info classInfo) singleJUnitMethod(method string) bool {
	if info.SuperName != "java.lang.Object" || info.needsJUnitDiscovery() || slices.Contains(info.MethodAnnotations, junitDisplayName) {
		return false
	}
	found := false
	for _, m := range info.AnnotatedMethods {
		// Class#foo also matches fooBar and every overload of foo.
		if strings.HasPrefix(m.name, method) {
			if found || !m.simpleTest || m.name != method {
				return false
			}
			found = true
		}
	}
	return found
}

func (info classInfo) needsJUnitDiscovery() bool {
	return info.HasInterfaces ||
		slices.Contains(info.ClassAnnotations, "Lorg/junit/jupiter/api/DisplayNameGeneration;") ||
		slices.Contains(info.ClassAnnotations, "Lorg/junit/jupiter/api/IndicativeSentencesGeneration;") ||
		slices.Contains(info.MethodAnnotations, "Lorg/junit/jupiter/api/TestFactory;")
}

// Ask JUnit about composed annotations once per type, using its own class loader.
func collectCustomAnnotations(names map[string]bool, descriptors []string) {
	for _, descriptor := range descriptors {
		if strings.HasPrefix(descriptor, "Lorg/junit/jupiter/") || strings.HasPrefix(descriptor, "Ljava/lang/") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(descriptor, "L"), ";")
		names[strings.ReplaceAll(name, "/", ".")] = true
	}
}

func junitRunnerSources() []sourceFile {
	return []sourceFile{
		{
			RelPath: "__MokaJUnitRunner.java",
			Bytes:   []byte(junitRunnerJavaSource),
		},
	}
}

const junitRunnerJavaSource = `import java.io.PrintStream;
import java.lang.annotation.Annotation;
import java.util.ArrayList;
import java.util.List;
import java.util.Optional;
import java.util.ServiceLoader;
import java.util.concurrent.ConcurrentHashMap;
import org.junit.platform.commons.support.AnnotationSupport;
import org.junit.platform.engine.FilterResult;
import org.junit.platform.engine.TestDescriptor;
import org.junit.platform.engine.TestEngine;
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

    public static void main(String[] args) throws java.io.IOException {
        long entered = System.currentTimeMillis();
        long init = System.nanoTime();
        long launch = 0;
        boolean asJson = false;
        boolean allowEmptyFilter = false;
        String filter = "";
        List<String> classNames = new ArrayList<String>();
        List<String> selectors = new ArrayList<String>();
        List<String> annotations = new ArrayList<String>();

        int i = 1; // args[0] is the completion marker
        while (i < args.length && !args[i].equals("--")) {
            String arg = args[i++];
            switch (arg) {
                case "--json" -> asJson = true;
                case "--timing" -> launch = Long.parseLong(args[i++]);
                case "--select" -> selectors.add(args[i++]);
                case "--annotation" -> annotations.add(args[i++]);
                case "--allow-empty-filter" -> allowEmptyFilter = true;
                case "--filter" -> filter = args[i++];
                default -> throw new IllegalArgumentException(arg);
            }
        }
        for (int j = i + 1; j < args.length; j++) {
            classNames.add(args[j]);
        }

        PrintStream output = System.out;
        if (asJson) {
            System.setOut(System.err);
        }

        LauncherDiscoveryRequestBuilder requestBuilder = LauncherDiscoveryRequestBuilder.request();
        if (selectors.isEmpty() || !standardJupiter() || hasCustomNames(annotations)) {
            selectors = classNames;
        }
        int methods = 0;
        for (String selector : selectors) {
            if (selector.indexOf('#') >= 0) {
                requestBuilder.selectors(DiscoverySelectors.selectMethod(selector));
                methods++;
            } else {
                requestBuilder.selectors(DiscoverySelectors.selectClass(selector));
            }
        }

        final String activeFilter = filter;
        if (!activeFilter.isEmpty()) {
            PostDiscoveryFilter matches = descriptor -> filterDescriptor(descriptor, activeFilter);
            requestBuilder.filters(matches);
        }

        LauncherDiscoveryRequest discoveryRequest = requestBuilder.build();
        Launcher launcher = LauncherFactory.create();

        final ConcurrentHashMap<String, Long> startTimes = new ConcurrentHashMap<String, Long>();
        final List<__MokaResult> results = new ArrayList<__MokaResult>();
        final int[] counts = new int[3]; // 0=passed, 1=failed, 2=skipped
        final long[] totalNanos = new long[1];
        final TestPlan[] currentPlan = new TestPlan[1];
        final long[] execution = new long[1];
        final boolean jsonMode = asJson;

        TestExecutionListener listener = new TestExecutionListener() {
            @Override
            public void testPlanExecutionStarted(TestPlan testPlan) {
                execution[0] = System.nanoTime();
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
        long discovery = System.nanoTime();
        launcher.execute(discoveryRequest);
        long report = System.nanoTime();

        int passed = counts[0];
        int failed = counts[1];
        int skipped = counts[2];

        if (!activeFilter.isEmpty() && !allowEmptyFilter && passed == 0 && failed == 0 && skipped == 0) {
            System.err.println("moka test: no tests matched filter \"" + activeFilter + "\"");
            System.exit(1);
            return;
        }
        if (asJson || !allowEmptyFilter || passed + failed + skipped > 0) {
            printSummary(output, asJson, passed, failed, skipped, totalNanos[0], results);
        }
        if (launch != 0) {
            long end = System.nanoTime();
            System.err.println("moka: junit: startup " + (entered - launch)
                    + "ms, init " + formatMs(discovery - init)
                    + ", discovery " + formatMs(execution[0] - discovery)
                    + ", execution " + formatMs(report - execution[0])
                    + ", report " + formatMs(end - report)
                    + " (" + selectors.size() + "/" + classNames.size() + " classes, "
                    + methods + (methods == 1 ? " method selector)" : " method selectors)"));
        }
        finish(args[0], output, failed);
    }

    // Let JUnit resolve meta-annotations. Only the annotation types named in
    // compiled tests are loaded. Other engines may have no Jupiter API at all.
    private static boolean hasCustomNames(List<String> annotations) {
        if (annotations.isEmpty()) return false;
        ClassLoader loader = Thread.currentThread().getContextClassLoader();
        try {
            Class<? extends Annotation> displayName = loader.loadClass(
                    "org.junit.jupiter.api.DisplayName").asSubclass(Annotation.class);
            Class<? extends Annotation> generator = loader.loadClass(
                    "org.junit.jupiter.api.DisplayNameGeneration").asSubclass(Annotation.class);
            for (String name : annotations) {
                Class<?> type = loader.loadClass(name);
                if (AnnotationSupport.isAnnotated(type, displayName)
                        || AnnotationSupport.isAnnotated(type, generator)) return true;
            }
            return false;
        } catch (ClassNotFoundException | LinkageError | RuntimeException unavailable) {
            return true;
        }
    }

    private static boolean standardJupiter() {
        ClassLoader loader = Thread.currentThread().getContextClassLoader();
        if (System.getProperty("junit.jupiter.displayname.generator.default") != null
                || loader.getResource("junit-platform.properties") != null) {
            return false;
        }
        // Check registered providers without constructing the engines twice.
        var engines = ServiceLoader.load(TestEngine.class, loader).stream().toList();
        return engines.size() == 1
                && engines.getFirst().type().getName().equals("org.junit.jupiter.engine.JupiterTestEngine");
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
