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
    private static final Map<String, String> MOKA_ENV = Map.of("MOKA_CACHE_DIR", MOKA_CACHE.toString());
    private static final Map<String, String> NO_ENV = Map.of();
    private static final List<String> SUITE_FLAGS = List.of("--single", "--gson", "--multifile");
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
                System.err.println("usage: moka run -- [--single] [--gson] [--multifile] [--response-only]");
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
            double[] mokaCold,
            double[] gradleCold,
            double[] mokaEdit,
            double[] gradleEdit,
            double[] mokaCached,
            double[] gradleCached) {

        void print(String editedFile) {
            System.out.println("1. Cold build (no daemon, empty build cache):");
            row("moka build (fat JAR)", mokaCold);
            row("gradle jar", gradleCold, mokaCold);
            System.out.println("\n2. Warm edited build (edit " + editedFile + ", median of " + mokaEdit.length + "):");
            row("moka build (fat JAR)", mokaEdit);
            row("gradle jar (config cache)", gradleEdit, mokaEdit);
            System.out.println("\n3. Cached build (no changes, median of " + mokaCached.length + "):");
            row("moka build (fat JAR)", mokaCached);
            row("gradle jar (config cache)", gradleCached, mokaCached);
        }
    }

    private BuildResults measureBuildSuite(
            Path mokaAppDir,
            Path gradleAppDir,
            Path mokaEditFile,
            Path gradleEditFile,
            String jarPath,
            int warmups,
            IntFunction<String> sourceGen) throws IOException, InterruptedException {
        resetMoka();
        Files.deleteIfExists(Path.of(jarPath));
        resetGradle(gradleAppDir);
        double[] mokaCold = {moka(mokaAppDir, "build", "-o", jarPath)};
        double[] gradleCold = {time(gradleAppDir, GRADLE, "--no-configuration-cache", "jar")};

        for (int i = 0; i < warmups; i++) {
            String source = sourceGen.apply(100 + i);
            Files.writeString(mokaEditFile, source);
            moka(mokaAppDir, "build", "-o", jarPath);
            Files.writeString(gradleEditFile, source);
            time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
        }

        double[] mokaEdit = new double[5];
        double[] gradleEdit = new double[5];
        for (int i = 0; i < 5; i++) {
            String source = sourceGen.apply(200 + i);
            Files.writeString(mokaEditFile, source);
            mokaEdit[i] = moka(mokaAppDir, "build", "-o", jarPath);
            Files.writeString(gradleEditFile, source);
            gradleEdit[i] = time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
        }

        time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
        double[] mokaCached = new double[5];
        double[] gradleCached = new double[5];
        for (int i = 0; i < 5; i++) {
            mokaCached[i] = moka(mokaAppDir, "build", "-o", jarPath);
            gradleCached[i] = time(gradleAppDir, GRADLE, "--configuration-cache", "jar");
        }
        return new BuildResults(mokaCold, gradleCold, mokaEdit, gradleEdit, mokaCached, gradleCached);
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

            BuildResults builds = measureBuildSuite(mokaAppDir, gradleAppDir, mokaMainFile, gradleMainFile, jarPath, 2, Bench::gsonSource);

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
            BuildResults builds = measureBuildSuite(mokaAppDir, gradleAppDir, mokaAuthorFile, gradleAuthorFile, jarPath, 3, Bench::authorSource);

            serverGet(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            double[] mokaEditRun = new double[3];
            double[] gradleEditRun = new double[3];
            for (int i = 0; i < 3; i++) {
                Files.writeString(mokaAuthorFile, authorSource(400 + i));
                mokaEditRun[i] = serverGet(mokaAppDir, MOKA_ENV, moka, "run");
                Files.writeString(gradleAuthorFile, authorSource(400 + i));
                gradleEditRun[i] = serverGet(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            double[] mokaCachedRun = new double[3];
            double[] gradleCachedRun = new double[3];
            for (int i = 0; i < 3; i++) {
                mokaCachedRun[i] = serverGet(mokaAppDir, MOKA_ENV, moka, "run");
                gradleCachedRun[i] = serverGet(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");
            }

            double mokaRssMb = mokaDaemonRssMb();
            double gradleRssMb = gradleDaemonRssMb();

            HttpBench.Latency mokaLatency = latency(mokaAppDir, MOKA_ENV, moka, "run");
            HttpBench.Latency gradleLatency = latency(gradleAppDir, NO_ENV, GRADLE, "--configuration-cache", "run");

            System.out.println("=== Suite 3: Multi-file 18-file HTTP server (moka-app vs gradle-app) ===");
            System.out.println("=== VERIFIED: GET /get returned HTTP 200 {\"author\":\"John Doe\"} on both moka and Gradle ===\n");
            builds.print("AuthorService.java");
            System.out.println("\n4. Edit 1 file -> compile + start HTTP server + GET /get 200 (median of 3):");
            row("moka run", mokaEditRun);
            row("gradle run (config cache)", gradleEditRun, mokaEditRun);
            System.out.println("\n5. Unchanged -> start HTTP server + GET /get 200 (median of 3):");
            row("moka run", mokaCachedRun);
            row("gradle run (config cache)", gradleCachedRun, mokaCachedRun);
            System.out.println("\n6. Resident daemon memory (RSS):");
            System.out.printf("   %-30s%7.1f MB%n", "moka worker daemon:", mokaRssMb);
            System.out.printf("   %-30s%7.1f MB%s%n", "gradle daemon:", gradleRssMb,
                    mokaRssMb > 0 ? "  (%.1fx more memory)".formatted(gradleRssMb / mokaRssMb) : "");
            System.out.println();
            printLatency(mokaLatency, gradleLatency);
        } finally {
            Files.writeString(mokaAuthorFile, mokaOriginal);
            Files.writeString(gradleAuthorFile, gradleOriginal);
        }
    }

    private void responseOnly() throws Exception {
        HttpBench.Latency mokaLatency = latency(root.resolve("moka-app"), MOKA_ENV, moka, "run");
        HttpBench.Latency gradleLatency = latency(root.resolve("gradle-app"), NO_ENV, GRADLE, "--configuration-cache", "run");
        printLatency(mokaLatency, gradleLatency);
    }

    private static void printLatency(HttpBench.Latency mokaLatency, HttpBench.Latency gradleLatency) {
        System.out.println("7. HTTP GET /get response time (first request + 200 warmup + 1000 measured keep-alive requests):");
        System.out.printf("   %-30s%s%n", "moka run:", mokaLatency.format());
        System.out.printf("   %-30s%s%n", "gradle run:", gradleLatency.format());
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

    private static HttpBench.Latency latency(Path workingDir, Map<String, String> environment, String... command)
            throws IOException, InterruptedException {
        try (Proc.Server server = Proc.Server.start(workingDir, environment, command)) {
            return HttpBench.measure(server.port(), 200, 1000);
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

    private static double gradleDaemonRssMb() throws IOException, InterruptedException {
        return Proc.run(null, NO_ENV, "ps", "-eo", "pid=,rss=,command=").out().lines()
                .filter(line -> line.contains("GradleDaemon"))
                .map(line -> line.strip().split("\\s+", 3))
                .mapToDouble(parts -> Long.parseLong(parts[1]) / 1024.0)
                .max()
                .orElse(0);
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
