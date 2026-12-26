package worker;

import java.io.BufferedReader;
import java.io.File;
import java.io.IOException;
import java.io.InputStreamReader;
import java.io.OutputStreamWriter;
import java.io.PrintWriter;
import java.io.StringWriter;
import java.net.StandardProtocolFamily;
import java.net.UnixDomainSocketAddress;
import java.nio.channels.Channels;
import java.nio.channels.ServerSocketChannel;
import java.nio.channels.SocketChannel;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Base64;
import java.util.List;
import java.util.concurrent.Semaphore;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;
import javax.tools.JavaCompiler;
import javax.tools.JavaFileObject;
import javax.tools.StandardJavaFileManager;
import javax.tools.ToolProvider;

public final class MokaWorker {
    private static final int JAVAC_BUDGET_KB = 2048;
    private static final int LINT_TASK_KB = 512;
    private static final Semaphore JAVAC_BUDGET = new Semaphore(JAVAC_BUDGET_KB, true);
    private static final JavaCompiler COMPILER = ToolProvider.getSystemJavaCompiler();
    private static final AtomicLong LAST_ACTIVITY = new AtomicLong(System.nanoTime());
    private static final AtomicBoolean RUNNING = new AtomicBoolean(true);

    public static void main(String[] args) throws Exception {
        if (COMPILER == null) {
            System.err.println("system JavaCompiler is unavailable");
            System.exit(2);
        }

        boolean stdio = false;
        String socketPath = null;
        long idleSeconds = 300;

        for (int i = 0; i < args.length; i++) {
            switch (args[i]) {
                case "--stdio":
                    stdio = true;
                    break;
                case "--socket":
                    if (i + 1 >= args.length) {
                        throw new IllegalArgumentException("--socket requires a path");
                    }
                    socketPath = args[++i];
                    break;
                case "--idle-seconds":
                    if (i + 1 >= args.length) {
                        throw new IllegalArgumentException("--idle-seconds requires a number");
                    }
                    idleSeconds = Long.parseLong(args[++i]);
                    break;
                default:
                    throw new IllegalArgumentException("unknown argument: " + args[i]);
            }
        }

        if (stdio) {
            runStdio();
            return;
        }
        if (socketPath == null || socketPath.isEmpty()) {
            throw new IllegalArgumentException("either --stdio or --socket <path> is required");
        }
        runSocketDaemon(Path.of(socketPath), idleSeconds);
    }

    private static void runStdio() throws IOException {
        BufferedReader reader = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));
        PrintWriter writer = new PrintWriter(new OutputStreamWriter(System.out, StandardCharsets.UTF_8), true);
        String line;
        while ((line = reader.readLine()) != null) {
            boolean keepRunning = handleLine(line, writer);
            if (!keepRunning) {
                break;
            }
        }
    }

    private static void runSocketDaemon(Path socketPath, long idleSeconds) throws IOException {
        Path parentDir = socketPath.getParent();
        if (parentDir != null) {
            Files.createDirectories(parentDir);
        }
        Files.deleteIfExists(socketPath);
        ServerSocketChannel serverChannel = ServerSocketChannel.open(StandardProtocolFamily.UNIX);
        serverChannel.bind(UnixDomainSocketAddress.of(socketPath));

        Runtime.getRuntime().addShutdownHook(new Thread(() -> {
            try {
                Files.deleteIfExists(socketPath);
            } catch (IOException ignored) {
            }
        }));

        if (idleSeconds > 0) {
            long idleNanos = idleSeconds * 1_000_000_000L;
            Thread watchdog = new Thread(() -> {
                while (RUNNING.get()) {
                    try {
                        Thread.sleep(2000);
                    } catch (InterruptedException interrupted) {
                        return;
                    }
                    if (System.nanoTime() - LAST_ACTIVITY.get() >= idleNanos) {
                        shutdownDaemon(serverChannel, socketPath);
                    }
                }
            }, "moka-idle-watchdog");
            watchdog.setDaemon(true);
            watchdog.start();
        }

        try {
            while (RUNNING.get()) {
                SocketChannel clientChannel;
                try {
                    clientChannel = serverChannel.accept();
                } catch (IOException acceptException) {
                    if (!RUNNING.get()) {
                        break;
                    }
                    throw acceptException;
                }
                Thread clientThread = new Thread(() -> serveClient(clientChannel, serverChannel, socketPath));
                clientThread.setDaemon(true);
                clientThread.start();
            }
        } finally {
            try {
                serverChannel.close();
            } catch (IOException ignored) {
            }
            Files.deleteIfExists(socketPath);
        }
    }

    private static void shutdownDaemon(ServerSocketChannel serverChannel, Path socketPath) {
        RUNNING.set(false);
        try {
            serverChannel.close();
        } catch (IOException ignored) {
        }
        try {
            Files.deleteIfExists(socketPath);
        } catch (IOException ignored) {
        }
        System.exit(0);
    }

    private static void serveClient(SocketChannel clientChannel, ServerSocketChannel serverChannel, Path socketPath) {
        try (SocketChannel channel = clientChannel;
             BufferedReader reader = new BufferedReader(new InputStreamReader(Channels.newInputStream(channel), StandardCharsets.UTF_8));
             PrintWriter writer = new PrintWriter(new OutputStreamWriter(Channels.newOutputStream(channel), StandardCharsets.UTF_8), true)) {
            String line;
            while ((line = reader.readLine()) != null) {
                boolean keepRunning = handleLine(line, writer);
                if (!keepRunning) {
                    writer.flush();
                    try {
                        channel.shutdownOutput();
                    } catch (IOException ignored) {
                    }
                    shutdownDaemon(serverChannel, socketPath);
                }
            }
        } catch (IOException ignored) {
        }
    }

    private static boolean handleLine(String line, PrintWriter writer) {
        LAST_ACTIVITY.set(System.nanoTime());
        if (line.isEmpty()) {
            return true;
        }
        if ("PING".equals(line)) {
            writer.println("PONG");
            return true;
        }
        if ("STOP".equals(line)) {
            writer.println("BYE");
            return false;
        }
        if (line.startsWith("COMPILE ")) {
            writer.println(handleCompile(line));
            return true;
        }
        if (line.startsWith("LINT ")) {
            writer.println(handleLint(line));
            return true;
        }
        writer.println("ERR 0 " + encode("unknown command: " + line));
        return true;
    }

    private static String handleCompile(String line) {
        long startNanos = System.nanoTime();
        String[] parts = line.split(" ");
        if (parts.length < 3) {
            return "ERR 0 " + encode("malformed COMPILE request");
        }

        int optionCount;
        try {
            optionCount = Integer.parseInt(parts[1]);
        } catch (NumberFormatException formatException) {
            return "ERR 0 " + encode("invalid option count");
        }
        if (optionCount < 0 || parts.length < 2 + optionCount + 1) {
            return "ERR 0 " + encode("invalid COMPILE argument count");
        }

        List<String> options = decodeRange(parts, 2, 2 + optionCount);
        List<String> files = decodeRange(parts, 2 + optionCount, parts.length);

        StringWriter writer = new StringWriter();
        boolean succeeded = false;
        JAVAC_BUDGET.acquireUninterruptibly(JAVAC_BUDGET_KB);
        try (StandardJavaFileManager fileManager = COMPILER.getStandardFileManager(null, null, StandardCharsets.UTF_8)) {
            Iterable<? extends JavaFileObject> compilationUnits = fileManager.getJavaFileObjectsFromStrings(files);
            JavaCompiler.CompilationTask task = COMPILER.getTask(writer, fileManager, null, options, null, compilationUnits);
            succeeded = Boolean.TRUE.equals(task.call());
        } catch (Exception compileException) {
            if (writer.getBuffer().length() == 0) {
                writer.write(compileException.getMessage() != null ? compileException.getMessage() : compileException.toString());
            }
        } finally {
            JAVAC_BUDGET.release(JAVAC_BUDGET_KB);
        }

        long elapsedMs = (System.nanoTime() - startNanos) / 1_000_000L;
        String status = succeeded ? "OK" : "ERR";
        return status + " " + elapsedMs + " " + encode(writer.toString());
    }

    private static String handleLint(String line) {
        long startNanos = System.nanoTime();
        String[] parts = line.split(" ");
        if (parts.length < 4) {
            return "ERR 0 " + encode("malformed LINT request");
        }

        int optionCount;
        try {
            optionCount = Integer.parseInt(parts[1]);
        } catch (NumberFormatException formatException) {
            return "ERR 0 " + encode("invalid lint option count");
        }
        int rulesIndex = 2 + optionCount;
        if (optionCount < 0 || rulesIndex >= parts.length) {
            return "ERR 0 " + encode("invalid LINT option count");
        }

        int ruleCount;
        try {
            ruleCount = Integer.parseInt(parts[rulesIndex]);
        } catch (NumberFormatException formatException) {
            return "ERR 0 " + encode("invalid lint rule count");
        }
        int filesIndex = rulesIndex + 1 + ruleCount;
        if (ruleCount < 0 || filesIndex >= parts.length) {
            return "ERR 0 " + encode("invalid LINT argument count");
        }

        List<String> options = decodeRange(parts, 2, rulesIndex);
        List<String> rules = decodeRange(parts, rulesIndex + 1, filesIndex);
        List<String> files = decodeRange(parts, filesIndex, parts.length);

        int sharedKb = (int) Math.min(JAVAC_BUDGET_KB, LINT_TASK_KB + sourceBytes(files) / 1024);
        LintRunner.Result result = lintWithin(sharedKb, options, rules, files);
        if (sharedKb < JAVAC_BUDGET_KB && ranOutOfMemory(result)) {
            result = lintWithin(JAVAC_BUDGET_KB, options, rules, files);
        }

        long elapsedMs = (System.nanoTime() - startNanos) / 1_000_000L;
        String status = result.ok() ? "OK" : "ERR";
        return status + " " + elapsedMs + " " + encode(LintDiagnostic.toJsonArray(result.diagnostics()));
    }

    private static LintRunner.Result lintWithin(int budgetKb, List<String> options, List<String> rules, List<String> files) {
        JAVAC_BUDGET.acquireUninterruptibly(budgetKb);
        try {
            return LintRunner.run(COMPILER, options, rules, files);
        } finally {
            JAVAC_BUDGET.release(budgetKb);
        }
    }

    private static long sourceBytes(List<String> files) {
        long total = 0;
        for (String file : files) {
            total += new File(file).length();
        }
        return total;
    }

    private static boolean ranOutOfMemory(LintRunner.Result result) {
        for (LintDiagnostic diagnostic : result.diagnostics()) {
            if (diagnostic.message().contains("OutOfMemoryError")) {
                return true;
            }
        }
        return false;
    }

    private static List<String> decodeRange(String[] parts, int from, int to) {
        List<String> decoded = new ArrayList<>(to - from);
        for (int i = from; i < to; i++) {
            decoded.add(decode(parts[i]));
        }
        return decoded;
    }

    private static String encode(String text) {
        return Base64.getEncoder().encodeToString(text.getBytes(StandardCharsets.UTF_8));
    }

    private static String decode(String encoded) {
        return new String(Base64.getDecoder().decode(encoded), StandardCharsets.UTF_8);
    }
}
