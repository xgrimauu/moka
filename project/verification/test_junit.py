"""Exercise the generated runner against real JUnit Platform (requires Maven Central)."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


CLI = Path(__file__).resolve().parents[2] / "cli/moka"


class JUnitTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temp.cleanup)
        cls.root = Path(temp.name)
        cls.env = dict(os.environ, MOKA_CACHE_DIR=str(cls.root / "cache"))
        cls.addClassCleanup(subprocess.run, [CLI, "daemon", "stop"], env=cls.env,
                            stdout=subprocess.DEVNULL, check=True)
        (cls.root / "moka.toml").write_text(
            'name = "junit-test"\njava = 8\n[test.maven]\n'
            '"org.junit.jupiter:junit-jupiter" = "5.11.4"\n')
        tests = cls.root / "src/test"
        tests.mkdir(parents=True)
        (tests / "Cases.java").write_text("""
package example;
import org.junit.jupiter.api.*;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;

class SampleTest {
    Runnable fixture = new Runnable() { public void run() {} };
    Class<?> helper = UnrelatedTest.class;
    @Test void simple() {}
    @ParameterizedTest @ValueSource(ints = {1, 2}) void numbers(int n) {}
    @Nested class Group { @Test void nested() {} }
}
class OtherTest {
    @Test @DisplayName("SampleTest alias") void alias() {}
}
class UnrelatedTest {
    Runnable fixture = new Runnable() { public void run() {} };
    @LocalTest void alsoRuns() {}
    @Test void first() {}
    @Test void second() {}
    @Test void secondAgain() {}
}
@Test @java.lang.annotation.Retention(java.lang.annotation.RetentionPolicy.RUNTIME)
@interface LocalTest {}
class PlainTest { void testPlain() {} }
""")

    def run_tests(self, *args):
        proc = subprocess.run([CLI, "test", "--json", *args], cwd=self.root, env=self.env,
                              text=True, capture_output=True, timeout=90)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        return json.loads(proc.stdout), proc.stderr

    def test_timing(self):
        report, err = self.run_tests("--timing")
        self.assertEqual(report["passed"], 10)
        self.assertRegex(err, r"junit: startup \S+ms, init \S+ms, discovery \S+ms, execution \S+ms, report \S+ms")
        self.assertIn("plain: startup ", err)
        report, err = self.run_tests("--filter", "SampleTest")
        self.assertNotIn("startup ", err)
        self.assertEqual(report["passed"], 5)  # includes the display name in OtherTest

    def test_selectors(self):
        for pattern, count, selectors in [
                ("SampleTest", 5, "2/3 classes"),
                ("SampleTest#numbers", 2, "1/3 classes, 0 method selectors"),
                ("UnrelatedTest#first", 1, "1/3 classes, 1 method selector"),
                ("UnrelatedTest#second", 2, "1/3 classes, 0 method selectors"),
                ("UnrelatedTest.first", 1, "1/3 classes, 1 method selector"),
                ("example.UnrelatedTest", 4, "1/3 classes"),
                ("alias", 1, "3/3 classes"),
                ("Group.nested", 1, "3/3 classes")]:
            with self.subTest(pattern=pattern):
                report, err = self.run_tests("--timing", "--filter", pattern)
                self.assertEqual(report["passed"], count)
                self.assertIn(selectors, err)

    def test_custom_display_names(self):
        report, err = self.run_tests(
            "--filter", "SampleTest", "--timing",
            "--jvm-arg=-Djunit.jupiter.displayname.generator.default="
            "org.junit.jupiter.api.DisplayNameGenerator$Simple")
        self.assertEqual(report["passed"], 5)
        self.assertIn("3/3 classes", err)

    def test_platform_properties(self):
        config = self.root / "src/test/resources/junit-platform.properties"
        config.parent.mkdir(exist_ok=True)
        config.write_text("junit.jupiter.displayname.generator.default="
                          "org.junit.jupiter.api.DisplayNameGenerator$Simple\n")
        self.addCleanup(config.unlink)
        report, err = self.run_tests("--timing", "--filter", "SampleTest")
        self.assertEqual(report["passed"], 5)
        self.assertIn("3/3 classes", err)

    def test_second_engine_keeps_full_discovery(self):
        source = self.root / "src/test/ExtraEngine.java"
        service = self.root / "src/test/resources/META-INF/services/org.junit.platform.engine.TestEngine"
        service.parent.mkdir(parents=True, exist_ok=True)
        service.write_text("example.ExtraEngine\n")
        self.addCleanup(service.unlink)
        source.write_text("""
package example;
import org.junit.platform.engine.*;
import org.junit.platform.engine.support.descriptor.EngineDescriptor;

public class ExtraEngine implements TestEngine {
    public String getId() { return "extra"; }
    public TestDescriptor discover(EngineDiscoveryRequest request, UniqueId id) {
        return new EngineDescriptor(id, getId());
    }
    public void execute(ExecutionRequest request) {}
}
""")
        self.addCleanup(source.unlink)
        report, err = self.run_tests("--timing", "--filter", "SampleTest")
        self.assertEqual(report["passed"], 5)
        self.assertIn("3/3 classes", err)

    def test_early_exit(self):
        extra = self.root / "src/test/ExitTest.java"
        self.addCleanup(extra.unlink)
        extra.write_text("""
package example;
class ExitTest { @org.junit.jupiter.api.Test void quit() { System.exit(0); } }
""")
        proc = subprocess.run([CLI, "test", "--filter", "ExitTest#quit", "--json"],
                              cwd=self.root, env=self.env, text=True, capture_output=True, timeout=90)
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertIn("test runner did not complete", proc.stderr)

    def test_generated_and_inherited_names(self):
        extra = self.root / "src/test/Names.java"
        self.addCleanup(extra.unlink)
        extra.write_text("""
package example;
import org.junit.jupiter.api.*;

@IndicativeSentencesGeneration
@DisplayName("SampleTest")
class Sentences { @Test void generated() {} }
abstract class Base { @Test @DisplayName("SampleTest base") void inherited() {} }
class Derived extends Base {}
class Outer { @Nested class Group { @Test void mentionsSampleTest() {} } }
class LongerSampleTest { @Test void overlap() {} }
""")
        report, _ = self.run_tests("--filter", "SampleTest")
        self.assertEqual(report["passed"], 9)

    def test_composed_annotations(self):
        extra = self.root / "src/test/Composed.java"
        self.addCleanup(extra.unlink)
        # JUnit's own @API comes from a dependency. A composed display
        # name can also live several annotations away from the test.
        extra.write_text("""
package example;
import java.lang.annotation.*;
import org.apiguardian.api.API;
import org.junit.jupiter.api.*;

@Retention(RetentionPolicy.RUNTIME) @DisplayName("SampleTest alias") @interface Alias {}
@Retention(RetentionPolicy.RUNTIME) @Alias @interface Indirect {}
class Composed {
    @Test @API(status=API.Status.STABLE) void external() {}
    @Test @Indirect void displayName() {}
}
""")
        report, _ = self.run_tests("--timing", "--filter", "SampleTest")
        self.assertEqual(report["passed"], 6)
        extra.write_text(extra.read_text().replace("@Test @Indirect", "@Test"))
        report, err = self.run_tests("--timing", "--filter", "SampleTest")
        self.assertEqual(report["passed"], 5)
        self.assertIn("2/4 classes", err)

    def test_ambiguous_names(self):
        extra = self.root / "src/test/Duplicate.java"
        self.addCleanup(extra.unlink)
        extra.write_text("""
package another;
class UnrelatedTest { @org.junit.jupiter.api.Test void first() {} }
""")
        report, err = self.run_tests("--filter", "UnrelatedTest#first", "--timing")
        self.assertCountEqual([t["class"] for t in report["tests"]],
                              ["example.UnrelatedTest", "another.UnrelatedTest"])
        self.assertIn("4/4 classes", err)

    def test_primitive_parameter_display_name(self):
        extra = self.root / "src/test/Primitive.java"
        self.addCleanup(extra.unlink)
        extra.write_text("""
package example;
class in { @org.junit.jupiter.api.Test void run() {} }
""")
        # "in" matches both the class and Jupiter's default "numbers(int)".
        report, _ = self.run_tests("--filter", "in")
        self.assertIn("example.SampleTest", [t["class"] for t in report["tests"]])

    def test_parallel_reporting(self):
        def outcomes(report):
            return [(t["class"], t["method"], t["status"]) for t in report["tests"]]

        serial, _ = self.run_tests()
        for mode in ("same_thread", "concurrent"):
            parallel, _ = self.run_tests(
                "--jvm-arg=-Djunit.jupiter.execution.parallel.enabled=true",
                "--jvm-arg=-Djunit.jupiter.execution.parallel.mode.classes.default=concurrent",
                f"--jvm-arg=-Djunit.jupiter.execution.parallel.mode.default={mode}",
                "--jvm-arg=-Djunit.jupiter.execution.parallel.config.strategy=fixed",
                "--jvm-arg=-Djunit.jupiter.execution.parallel.config.fixed.parallelism=2")
            self.assertCountEqual(outcomes(serial), outcomes(parallel))

    def test_junit_runner_reuse_across_targets(self):
        self.run_tests("--filter", "SampleTest", "--release", "8")
        report, err = self.run_tests("--filter", "SampleTest", "--release", "17", "--timing")
        self.assertEqual(report["passed"], 5)
        self.assertRegex(err, r"runner \S+ms \(cached\)")

        def versions(name):
            classes = (self.root / "cache/builds").glob(f"*/classes/{name}.class")
            return {int.from_bytes(path.read_bytes()[6:8], "big") for path in classes}

        self.assertEqual(versions("example/SampleTest"), {52, 61})  # Java 8 and 17
        self.assertEqual(versions("__MokaJUnitRunner"), {69})  # Java 25


if __name__ == "__main__":
    unittest.main()
