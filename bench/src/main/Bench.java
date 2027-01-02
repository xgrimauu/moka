package bench;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.Path;
import java.util.Comparator;
import java.util.List;
import java.util.Map;
import java.util.function.IntFunction;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import java.util.stream.Stream;

public final class Bench {

    private static final Path MOKA_CACHE = Path.of("/tmp/moka-bench-java-cache");
    private static final Path OUT = Path.of("/tmp/moka-bench-java-out");
    private static final String GRADLE = Files.isExecutable(Path.of("/opt/homebrew/bin/gradle")) ? "/opt/homebrew/bin/gradle" : "gradle";
    private static final String HELLO_OUTPUT = "hello-single-file";
    private static final String AUTHOR_SERVICE = "src/main/java/com/xavi/microserver/service/AuthorService.java";
    private static final Pattern LIVE_GRADLE_DAEMON = Pattern.compile("^\\s*(\\d+)\\s+(?:IDLE|BUSY|CANCELED|BROKEN)\\b", Pattern.MULTILINE);
    private static final Map<String, String> MOKA_ENV = Map.of("MOKA_CACHE_DIR", MOKA_CACHE.toString());
    private static final Map<String, String> NO_ENV = Map.of();
    private static final List<String> SUITE_FLAGS = List.of("--single", "--gson", "--multifile", "--web");
    private static final Pattern DAEMON_PID = Pattern.compile("pid=(\\d+)");

    private final Path root;
    private final String moka;
    private final String javac;
    private final String java;

    private Bench(Path root) {
        this.root = root;
        Path localMoka = root.resolve("../cli/moka").normalize();
        this.moka = (Files.isExecutable(localMoka) ? localMoka : Path.of(System.getProperty("user.home"), ".local/bin/moka")).toString();
        this.javac = jdkTool("javac");
        this.java = jdkTool("java");
    }

    public static void main(String[] args) throws Exception {
        List<String> flags = List.of(args);
        for (String flag : flags) {
            if (!SUITE_FLAGS.contains(flag) && !flag.equals("--response-only")) {
                System.err.println("usage: moka run -- [--single] [--gson] [--multifile] [--web] [--response-only]");
                System.exit(2);
            }
        }
        Path workingDir = Path.of("").toAbsolutePath();
        Bench bench = new Bench(Files.isDirectory(workingDir.resolve("moka-app")) ? workingDir : workingDir.resolve("bench"));
        Files.createDirectories(OUT);
        try {
            if (flags.contains("--response-only")) {
                bench.responseOnly();
                return;
            }
            boolean runAllSuites = flags.stream().noneMatch(SUITE_FLAGS::contains);
            if (runAllSuites || flags.contains("--single")) {
                bench.singleFile();
            }
            if (runAllSuites || flags.contains("--gson")) {
                bench.gson();
            }
            if (runAllSuites || flags.contains("--multifile")) {
                bench.multiFile();
            }
            if (runAllSuites || flags.contains("--web")) {
                bench.web();
            }
        } finally {
            Proc.runQuietly(null, MOKA_ENV, bench.moka, "daemon", "stop");
            deleteTree(OUT);
        }
    }

    private void singleFile() throws Exception {
        Path suiteDir = root.resolve("single-file");
        Path helloFile = suiteDir.resolve("Hello.java");
        String mokaOutputDir = OUT.resolve("single-moka").toString();
        String javacOutputDir = OUT.resolve("single-javac").toString();
        String originalSource = Files.readString(helloFile);
        try {
            resetMoka();
            double[] mokaCold = {moka(suiteDir, "build", "-o", mokaOutputDir, "Hello.java")};
            double[] javacCold = {time(suiteDir, javac, "-d", javacOutputDir, "Hello.java")};

            Files.writeString(helloFile, helloSource(100));
            moka(suiteDir, "build", "-o", mokaOutputDir, "Hello.java");

            double[] mokaEdit = new double[5];
            double[] javacEdit = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(helloFile, helloSource(200 + i));
                mokaEdit[i] = moka(suiteDir, "build", "-o", mokaOutputDir, "Hello.java");
                javacEdit[i] = time(suiteDir, javac, "-d", javacOutputDir, "Hello.java");
            }

            double[] mokaCached = new double[5];
            for (int i = 0; i < 5; i++) {
                mokaCached[i] = moka(suiteDir, "build", "-o", mokaOutputDir, "Hello.java");
            }

            double[] mokaEditRun = new double[5];
            double[] javacJavaEditRun = new double[5];
            double[] launcherEditRun = new double[5];
            for (int i = 0; i < 5; i++) {
                Files.writeString(helloFile, helloSource(400 + i));
                mokaEditRun[i] = output(HELLO_OUTPUT, suiteDir, MOKA_ENV, moka, "run", "Hello.java");
                javacJavaEditRun[i] = time(suiteDir, javac, "-d", javacOutputDir, "Hello.java")
                        + output(HELLO_OUTPUT, suiteDir, NO_ENV, java, "-cp", javacOutputDir, "Hello");
                launcherEditRun[i] = output(HELLO_OUTPUT, suiteDir, NO_ENV, java, "Hello.java");
            }

            double[] mokaCachedRun = new double[5];
            double[] launcherCachedRun = new double[5];
            for (int i = 0; i < 5; i++) {
                mokaCachedRun[i] = output(HELLO_OUTPUT, suiteDir, MOKA_ENV, moka, "run", "Hello.java");
                launcherCachedRun[i] = output(HELLO_OUTPUT, suiteDir, NO_ENV, java, "Hello.java");
            }

            System.out.println("=== Suite 1: Plain single Java file (single-file/Hello.java) ===\n");
            System.out.println("1. Cold build (no daemon, empty cache):");
            row("moka build", mokaCold);
            row("javac", javacCold, mokaCold);
            System.out.println("\n2. Warm edited build (edit Hello.java, median of 5):");
            row("moka build (worker daemon)", mokaEdit);
            row("javac", javacEdit, mokaEdit);
            System.out.println("\n3. Cached build (no changes, median of 5):");
            row("moka build", mokaCached);
            System.out.println("\n4. Warm edited run (edit Hello.java, median of 5):");
            row("moka run", mokaEditRun);
            row("javac + java", javacJavaEditRun, mokaEditRun);
            row("java Hello.java", launcherEditRun, mokaEditRun);
            System.out.println("\n5. Cached run (no changes, median of 5):");
            row("moka run", mokaCachedRun);
            row("java Hello.java", launcherCachedRun, mokaCachedRun);
            System.out.println();
        } finally {
            Files.writeString(helloFile, originalSource);
        }
    }

    private record BuildResults(
            String gradleTask,
            double[] mokaCold,
            double[] gradleCold,
            double[] mokaEdit,
            double[] gradleEdit,
            double[] mokaCached,
            double[] gradleCached) {

        void print(String editedFile) {
            System.out.println("1. Cold build (no daemon, empty build cache):");
            row("moka build (fat JAR)", mokaCold);
            row("gradle " + gradleTask, gradleCold, mokaCold);
            System.out.println("\n2. Warm edited build (edit " + editedFile + ", median of " + mokaEdit.length + "):");
            row("moka build (fat JAR)", mokaEdit);
            row("gradle " + gradleTask + " (config cache)", gradleEdit, mokaEdit);
            System.out.println("\n3. Cached build (no changes, median of " + mokaCached.length + "):");
            row("moka build (fat JAR)", mokaCached);
            row("gradle " + gradleTask + " (config cache)", gradleCached, mokaCached);
        }
    }

    private record RunResults(
            String gradleTask,
            double[] mokaEdit,
            double[] gradleEdit,
            double[] mokaCached,
            double[] gradleCached) {

        void print() {
            System.out.println("\n4. Edit 1 file -> compile + start HTTP server + GET /get 200 (median of " + mokaEdit.length + "):");
            row("moka run", mokaEdit);
            row("gradle " + gradleTask + " (config cache)", gradleEdit, mokaEdit);
            System.out.println("\n5. Unchanged -> start HTTP server + GET /get 200 (median of " + mokaCached.length + "):");
            row("moka run", mokaCached);
            row("gradle " + gradleTask + " (config cache)", gradleCached, mokaCached);
        }
    }

    private record Served(HttpBench.Latency mokaLatency, HttpBench.Latency gradleLatency, double mokaRssMb, double gradleRssMb) {}

    private BuildResults measureBuildSuite(
            Path mokaAppDir,
            Path gradleAppDir,
            Path mokaEditFile,
            Path gradleEditFile,
            String jarPath,
            String gradleTask,
            int warmups,
            IntFunction<String> sourceGen) throws IOException, InterruptedException {
        resetMoka();
        Files.deleteIfExists(Path.of(jarPath));
        resetGradle(gradleAppDir);
        double[] mokaCold = {moka(mokaAppDir, "build", "-o", jarPath)};
        double[] gradleCold = {time(gradleAppDir, GRADLE, "--no-configuration-cache", gradleTask)};

        for (int i = 0; i < warmups; i++) {
            String source = sourceGen.apply(100 + i);
            Files.writeString(mokaEditFile, source);
            moka(mokaAppDir, "build", "-o", jarPath);
            Files.writeString(gradleEditFile, source);
            time(gradleAppDir, GRADLE, "--configuration-cache", gradleTask);
        }

        double[] mokaEdit = new double[5];
        double[] gradleEdit = new double[5];
        for (int i = 0; i < 5; i++) {
            String source = sourceGen.apply(200 + i);
            Files.writeString(mokaEditFile, source);
            mokaEdit[i] = moka(mokaAppDir, "build", "-o", jarPath);
            Files.writeString(gradleEditFile, source);
            gradleEdit[i] = time(gradleAppDir, GRADLE, "--configuration-cache", gradleTask);
        }

        time(gradleAppDir, GRADLE, "--configuration-cache", gradleTask);
        double[] mokaCached = new double[5];
        double[] gradleCached = new double[5];
        for (int i = 0; i < 5; i++) {
            mokaCached[i] = moka(mokaAppDir, "build", "-o", jarPath);
            gradleCached[i] = time(gradleAppDir, GRADLE, "--configuration-cache", gradleTask);
        }
        return new BuildResults(gradleTask, mokaCold, gradleCold, mokaEdit, gradleEdit, mokaCached, gradleCached);
    }

    private RunResults measureServerRuns(
            Path mokaAppDir,
            Path gradleAppDir,
            Path mokaEditFile,
            Path gradleEditFile,
            String gradleTask,
            IntFunction<String> sourceGen) throws IOException, InterruptedException {
        serverGet(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", gradleTask);
        double[] mokaEdit = new double[5];
        double[] gradleEdit = new double[5];
        for (int i = 0; i < 5; i++) {
            String source = sourceGen.apply(400 + i);
            Files.writeString(mokaEditFile, source);
            mokaEdit[i] = serverGet(mokaAppDir, MOKA_ENV, moka, "run");
            Files.writeString(gradleEditFile, source);
            gradleEdit[i] = serverGet(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", gradleTask);
        }

        double[] mokaCached = new double[5];
        double[] gradleCached = new double[5];
        for (int i = 0; i < 5; i++) {
            mokaCached[i] = serverGet(mokaAppDir, MOKA_ENV, moka, "run");
            gradleCached[i] = serverGet(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", gradleTask);
        }
        return new RunResults(gradleTask, mokaEdit, gradleEdit, mokaCached, gradleCached);
    }

    private void gson() throws Exception {
        Path mokaAppDir = root.resolve("gson-app");
        Path gradleAppDir = root.resolve("gradle-gson-app");
        Path mokaMainFile = mokaAppDir.resolve("src/main/Main.java");
        Path gradleMainFile = gradleAppDir.resolve("src/main/java/Main.java");
        String jarPath = OUT.resolve("gson-app.jar").toString();
        String mokaOriginal = Files.readString(mokaMainFile);
        String gradleOriginal = Files.readString(gradleMainFile);
        try {
            moka(mokaAppDir, "sync");
            output(HttpBench.EXPECTED_BODY, mokaAppDir, MOKA_ENV, moka, "run");
            moka(mokaAppDir, "build", "-o", jarPath);
            output(HttpBench.EXPECTED_BODY, mokaAppDir, NO_ENV, java, "-jar", jarPath);
            output(HttpBench.EXPECTED_BODY, gradleAppDir, NO_ENV, GRADLE, "run");

            BuildResults builds = measureBuildSuite(mokaAppDir, gradleAppDir, mokaMainFile, gradleMainFile, jarPath, "jar", 2, Bench::gsonSource);

            output(HttpBench.EXPECTED_BODY, gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            double[] mokaEditRun = new double[3];
            double[] gradleEditRun = new double[3];
            for (int i = 0; i < 3; i++) {
                Files.writeString(mokaMainFile, gsonSource(400 + i));
                mokaEditRun[i] = output(HttpBench.EXPECTED_BODY, mokaAppDir, MOKA_ENV, moka, "run");
                Files.writeString(gradleMainFile, gsonSource(400 + i));
                gradleEditRun[i] = output(HttpBench.EXPECTED_BODY, gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            double[] mokaCachedRun = new double[3];
            double[] gradleCachedRun = new double[3];
            for (int i = 0; i < 3; i++) {
                mokaCachedRun[i] = output(HttpBench.EXPECTED_BODY, mokaAppDir, MOKA_ENV, moka, "run");
                gradleCachedRun[i] = output(HttpBench.EXPECTED_BODY, gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            System.out.println("=== Suite 2: Java with Maven Central Gson (gson-app vs gradle-gson-app) ===");
            System.out.println("=== VERIFIED: {\"author\":\"John Doe\"} on moka run, java -jar fat JAR and gradle run ===\n");
            builds.print("Main.java");
            System.out.println("\n4. Warm edited run (edit Main.java, median of 3):");
            row("moka run", mokaEditRun);
            row("gradle run (config cache)", gradleEditRun, mokaEditRun);
            System.out.println("\n5. Cached run (no changes, median of 3):");
            row("moka run", mokaCachedRun);
            row("gradle run (config cache)", gradleCachedRun, mokaCachedRun);
            System.out.println();
        } finally {
            Files.writeString(mokaMainFile, mokaOriginal);
            Files.writeString(gradleMainFile, gradleOriginal);
        }
    }

    private void multiFile() throws Exception {
        Path mokaAppDir = root.resolve("moka-app");
        Path gradleAppDir = root.resolve("gradle-app");
        Path mokaAuthorFile = mokaAppDir.resolve(AUTHOR_SERVICE);
        Path gradleAuthorFile = gradleAppDir.resolve(AUTHOR_SERVICE);
        String jarPath = OUT.resolve("moka-app.jar").toString();
        String mokaOriginal = Files.readString(mokaAuthorFile);
        String gradleOriginal = Files.readString(gradleAuthorFile);
        try {
            BuildResults builds = measureBuildSuite(mokaAppDir, gradleAppDir, mokaAuthorFile, gradleAuthorFile, jarPath, "jar", 3, Bench::authorSource);
            RunResults runs = measureServerRuns(mokaAppDir, gradleAppDir, mokaAuthorFile, gradleAuthorFile, "run", Bench::authorSource);

            double mokaRssMb = mokaDaemonRssMb();
            double gradleRssMb = gradleDaemonRssMb(gradleAppDir);

            System.out.println("=== Suite 3: Multi-file 18-file HTTP server (moka-app vs gradle-app) ===");
            System.out.println("=== VERIFIED: GET /get returned HTTP 200 {\"author\":\"John Doe\"} on both moka and Gradle ===\n");
            builds.print("AuthorService.java");
            runs.print();
            System.out.println("\n6. Resident daemon memory (RSS):");
            System.out.printf("   %-30s%7.1f MiB%n", "moka worker daemon:", mokaRssMb);
            System.out.printf("   %-30s%7.1f MiB%s%n", "gradle daemon:", gradleRssMb,
                    mokaRssMb > 0 ? "  (%.1fx more memory)".formatted(gradleRssMb / mokaRssMb) : "");
            System.out.println();
            printJarLatency(mokaAppDir, gradleAppDir, jarPath);
        } finally {
            Files.writeString(mokaAuthorFile, mokaOriginal);
            Files.writeString(gradleAuthorFile, gradleOriginal);
        }
    }

    // The same four-test JSON service on moka-web and on Spring Boot. Unlike the other suites this compares
    // two stacks, not only two build tools: the frameworks differ as well.
    private void web() throws Exception {
        Path mokaAppDir = root.resolve("web-app");
        Path gradleAppDir = root.resolve("gradle-web-app");
        Path mokaServiceFile = mokaAppDir.resolve("src/main/authors/AuthorService.java");
        Path gradleServiceFile = gradleAppDir.resolve("src/main/java/authors/AuthorService.java");
        Path mokaTestFile = mokaAppDir.resolve("src/test/authors/AuthorsTest.java");
        Path gradleTestFile = gradleAppDir.resolve("src/test/java/authors/AuthorsTest.java");
        Path mokaJar = OUT.resolve("web-app.jar");
        Path gradleJar = gradleAppDir.resolve("build/libs/web-app.jar");
        String mokaServiceOriginal = Files.readString(mokaServiceFile);
        String gradleServiceOriginal = Files.readString(gradleServiceFile);
        String mokaTestOriginal = Files.readString(mokaTestFile);
        String gradleTestOriginal = Files.readString(gradleTestFile);
        try {
            // Download moka-web, Spring Boot and the test libraries before anything is timed.
            moka(mokaAppDir, "sync");
            time(gradleAppDir, GRADLE, "bootJar", "test");

            BuildResults builds = measureBuildSuite(
                    mokaAppDir, gradleAppDir, mokaServiceFile, gradleServiceFile, mokaJar.toString(), "bootJar", 3, Bench::webAuthorSource);
            RunResults runs = measureServerRuns(mokaAppDir, gradleAppDir, mokaServiceFile, gradleServiceFile, "bootRun", Bench::webAuthorSource);

            moka(mokaAppDir, "build", "-o", mokaJar.toString());
            time(gradleAppDir, GRADLE, "--configuration-cache", "bootJar");
            double[] mokaJarStart = new double[5];
            double[] gradleJarStart = new double[5];
            for (int i = 0; i < 5; i++) {
                mokaJarStart[i] = serverGet(mokaAppDir, NO_ENV, java, "-jar", mokaJar.toString());
                gradleJarStart[i] = serverGet(gradleAppDir, NO_ENV, java, "-jar", gradleJar.toString());
            }

            moka(mokaAppDir, "test");
            time(gradleAppDir, GRADLE, "--configuration-cache", "test");
            double[] mokaEditTest = new double[5];
            double[] gradleEditTest = new double[5];
            for (int i = 0; i < 5; i++) {
                bumpRevision(mokaTestFile, 200 + i);
                mokaEditTest[i] = moka(mokaAppDir, "test");
                bumpRevision(gradleTestFile, 200 + i);
                gradleEditTest[i] = time(gradleAppDir, GRADLE, "--configuration-cache", "test");
            }

            // moka test runs the tests every time. Gradle skips an up-to-date test task, so --rerun makes it run them too.
            time(gradleAppDir, GRADLE, "--configuration-cache", "test", "--rerun");
            double[] mokaRerunTest = new double[5];
            double[] gradleRerunTest = new double[5];
            for (int i = 0; i < 5; i++) {
                mokaRerunTest[i] = moka(mokaAppDir, "test");
                gradleRerunTest[i] = time(gradleAppDir, GRADLE, "--configuration-cache", "test", "--rerun");
            }

            double mokaJarMb = Files.size(mokaJar) / (1024.0 * 1024.0);
            double gradleJarMb = Files.size(gradleJar) / (1024.0 * 1024.0);
            double mokaDaemonMb = mokaDaemonRssMb();
            double gradleDaemonMb = gradleDaemonRssMb(gradleAppDir);
            Served served = serveJars(mokaAppDir, mokaJar.toString(), gradleAppDir, gradleJar.toString());

            System.out.println("=== Suite 4: JSON HTTP service (web-app on moka-web vs gradle-web-app on Spring Boot) ===");
            System.out.println("=== VERIFIED: GET /get returned HTTP 200 {\"author\":\"John Doe\"} on both moka-web and Spring Boot ===\n");
            builds.print("AuthorService.java");
            runs.print();
            System.out.println("\n6. Fat JAR -> java -jar + GET /get 200 (median of 5):");
            row("moka-web JAR", mokaJarStart);
            row("Spring Boot JAR", gradleJarStart, mokaJarStart);
            System.out.println("\n7. Edit 1 test file -> compile + run 4 tests (median of 5):");
            row("moka test", mokaEditTest);
            row("gradle test (config cache)", gradleEditTest, mokaEditTest);
            System.out.println("\n8. Unchanged -> run 4 tests again (median of 5):");
            row("moka test", mokaRerunTest);
            row("gradle test --rerun", gradleRerunTest, mokaRerunTest);
            System.out.println("\n9. Fat JAR size:");
            megabytes("moka-web JAR", mokaJarMb, 0);
            megabytes("Spring Boot JAR", gradleJarMb, mokaJarMb);
            System.out.println("\n10. Resident daemon memory (RSS):");
            megabytes("moka worker daemon", mokaDaemonMb, 0);
            megabytes("gradle daemon", gradleDaemonMb, mokaDaemonMb);
            System.out.println("\n11. Resident service memory (RSS of java -jar after 1201 requests):");
            megabytes("moka-web service", served.mokaRssMb(), 0);
            megabytes("Spring Boot service", served.gradleRssMb(), served.mokaRssMb());
            System.out.println();
            printLatency(12, "moka-web JAR", served.mokaLatency(), "Spring Boot JAR", served.gradleLatency());
        } finally {
            Files.writeString(mokaServiceFile, mokaServiceOriginal);
            Files.writeString(gradleServiceFile, gradleServiceOriginal);
            Files.writeString(mokaTestFile, mokaTestOriginal);
            Files.writeString(gradleTestFile, gradleTestOriginal);
        }
    }

    // Both JARs run under the same java command, at the same time, so the latency row compares the two
    // builds and nothing else.
    private Served serveJars(Path mokaAppDir, String mokaJar, Path gradleAppDir, String gradleJar) throws IOException, InterruptedException {
        try (Proc.Server mokaServer = Proc.Server.start(mokaAppDir, NO_ENV, java, "-jar", mokaJar);
             Proc.Server gradleServer = Proc.Server.start(gradleAppDir, NO_ENV, java, "-jar", gradleJar)) {
            HttpBench.Latency[] latencies = HttpBench.measureInTurns(mokaServer.port(), gradleServer.port(), 200, 1000);
            return new Served(latencies[0], latencies[1], rssMb(Long.toString(mokaServer.pid())), rssMb(Long.toString(gradleServer.pid())));
        }
    }

    private void responseOnly() throws Exception {
        printJarLatency(root.resolve("moka-app"), root.resolve("gradle-app"), OUT.resolve("moka-app.jar").toString());
    }

    private void printJarLatency(Path mokaAppDir, Path gradleAppDir, String mokaJar) throws IOException, InterruptedException {
        moka(mokaAppDir, "build", "-o", mokaJar);
        time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
        Served served = serveJars(mokaAppDir, mokaJar, gradleAppDir, gradleAppDir.resolve("build/libs/microserver.jar").toString());
        printLatency(7, "moka JAR", served.mokaLatency(), "gradle JAR", served.gradleLatency());
    }

    private static void printLatency(int number, String mokaLabel, HttpBench.Latency mokaLatency, String gradleLabel, HttpBench.Latency gradleLatency) {
        System.out.println(number + ". HTTP GET /get response time (first request + 200 warmup + 1000 measured keep-alive requests, the two servers in turns):");
        System.out.printf("   %-30s%s%n", mokaLabel + ":", mokaLatency.format());
        System.out.printf("   %-30s%s%n", gradleLabel + ":", gradleLatency.format());
    }

    private double moka(Path workingDir, String... args) throws IOException, InterruptedException {
        return Proc.run(workingDir, MOKA_ENV, command(moka, args)).ms();
    }

    private static double time(Path workingDir, String... command) throws IOException, InterruptedException {
        return Proc.run(workingDir, NO_ENV, command).ms();
    }

    private static double output(String expected, Path workingDir, Map<String, String> environment, String... command)
            throws IOException, InterruptedException {
        Proc.Result result = Proc.run(workingDir, environment, command);
        if (result.out().lines().noneMatch(expected::equals)) {
            throw new IllegalStateException("Expected output " + expected + " from " + String.join(" ", command)
                    + "\nSTDOUT:\n" + result.out() + "\nSTDERR:\n" + result.err());
        }
        return result.ms();
    }

    private static double serverGet(Path workingDir, Map<String, String> environment, String... command) throws IOException, InterruptedException {
        long startNanos = System.nanoTime();
        try (Proc.Server server = Proc.Server.start(workingDir, environment, command)) {
            HttpBench.getOk(server.port());
            return (System.nanoTime() - startNanos) / 1e6;
        }
    }

    private double mokaDaemonRssMb() throws IOException, InterruptedException {
        Matcher matcher = DAEMON_PID.matcher(Proc.run(null, MOKA_ENV, moka, "daemon", "status").out());
        return matcher.find() ? rssMb(matcher.group(1)) : 0;
    }

    private static double rssMb(String pid) throws IOException, InterruptedException {
        String rssKilobytes = Proc.run(null, NO_ENV, "ps", "-o", "rss=", "-p", pid).out().strip();
        return rssKilobytes.isEmpty() ? 0 : Long.parseLong(rssKilobytes) / 1024.0;
    }

    // gradle --status lists the daemons of this Gradle version only, so a daemon another build left running is not counted.
    private static double gradleDaemonRssMb(Path project) throws IOException, InterruptedException {
        String status = Proc.run(project, NO_ENV, GRADLE, "--status").out();
        Matcher matcher = LIVE_GRADLE_DAEMON.matcher(status);
        if (!matcher.find()) {
            throw new IllegalStateException("No live Gradle daemon in gradle --status:\n" + status);
        }
        double largestMb = 0;
        do {
            largestMb = Math.max(largestMb, rssMb(matcher.group(1)));
        } while (matcher.find());
        return largestMb;
    }

    private void resetMoka() throws IOException, InterruptedException {
        Proc.runQuietly(null, MOKA_ENV, moka, "daemon", "stop");
        if (!Files.isDirectory(MOKA_CACHE)) {
            return;
        }
        // Keep downloaded Maven JARs so cold builds measure compilation, not network.
        try (Stream<Path> entries = Files.list(MOKA_CACHE)) {
            for (Path entry : entries.filter(entry -> !entry.getFileName().toString().equals("deps")).toList()) {
                deleteTree(entry);
            }
        }
    }

    private static void resetGradle(Path project) throws IOException, InterruptedException {
        Proc.runQuietly(project, NO_ENV, GRADLE, "--stop");
        deleteTree(project.resolve("build"));
        deleteTree(project.resolve(".gradle"));
    }

    private static void deleteTree(Path path) throws IOException {
        if (!Files.exists(path, LinkOption.NOFOLLOW_LINKS)) {
            return;
        }
        try (Stream<Path> walk = Files.walk(path)) {
            for (Path entry : walk.sorted(Comparator.reverseOrder()).toList()) {
                Files.delete(entry);
            }
        }
    }

    private static void row(String label, double[] samples) {
        System.out.printf("   %-30s%s%n", label + ":", Stats.summary(samples));
    }

    private static void row(String label, double[] samples, double[] mokaSamples) {
        System.out.printf("   %-30s%s  %s%n", label + ":", Stats.summary(samples), Stats.versus(samples, mokaSamples));
    }

    private static void megabytes(String label, double megabytes, double mokaMegabytes) {
        System.out.printf("   %-30s%7.2f MiB%s%n", label + ":", megabytes,
                mokaMegabytes > 0 ? "  (%.1fx larger)".formatted(megabytes / mokaMegabytes) : "");
    }

    private static void bumpRevision(Path file, int revision) throws IOException {
        String source = Files.readString(file);
        String edited = source.replaceFirst("REV = \\d+", "REV = " + revision);
        if (edited.equals(source)) {
            throw new IllegalStateException("No other REV to replace in " + file);
        }
        Files.writeString(file, edited);
    }

    private static String[] command(String program, String... args) {
        String[] command = new String[args.length + 1];
        command[0] = program;
        System.arraycopy(args, 0, command, 1, args.length);
        return command;
    }

    private static String jdkTool(String name) {
        String javaHome = System.getenv("JAVA_HOME");
        if (javaHome != null && !javaHome.isBlank()) {
            Path tool = Path.of(javaHome, "bin", name);
            if (Files.isExecutable(tool)) {
                return tool.toString();
            }
        }
        return name;
    }

    private static String helloSource(int revision) {
        return """
                public class Hello {
                    private static final int REV = %d;

                    public static void main(String[] args) {
                        System.out.println("hello-single-file");
                    }
                }
                """.formatted(revision);
    }

    private static String gsonSource(int revision) {
        return """
                import com.google.gson.Gson;
                import java.util.Map;

                public class Main {
                    private static final int REV = %d;

                    public static void main(String[] args) {
                        System.out.println(new Gson().toJson(Map.of("author", "John Doe")));
                    }
                }
                """.formatted(revision);
    }

    private static String webAuthorSource(int revision) {
        return """
                package authors;

                public final class AuthorService {

                    private static final int REV = %d;
                    private static final AuthorProfile AUTHOR = new AuthorProfile("John Doe");

                    public AuthorProfile currentAuthor() {
                        return REV >= 0 ? AUTHOR : AUTHOR;
                    }
                }
                """.formatted(revision);
    }

    private static String authorSource(int revision) {
        return """
                package com.xavi.microserver.service;

                import com.xavi.microserver.model.AuthorProfile;

                public final class AuthorService {

                    private static final int REV = %d;
                    private static final AuthorProfile AUTHOR = new AuthorProfile("John Doe");

                    public AuthorProfile currentAuthor() {
                        return REV >= 0 ? AUTHOR : AUTHOR;
                    }
                }
                """.formatted(revision);
    }
}
