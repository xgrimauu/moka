package bench;

import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStreamReader;
import java.lang.ProcessBuilder.Redirect;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;

final class Proc {

    record Result(double ms, String out, String err) {}

    private Proc() {}

    static Result run(Path workingDir, Map<String, String> environment, String... command) throws IOException, InterruptedException {
        Path stdoutFile = Files.createTempFile("moka-bench-out", ".txt");
        Path stderrFile = Files.createTempFile("moka-bench-err", ".txt");
        try {
            ProcessBuilder builder = builder(workingDir, environment, command)
                    .redirectOutput(stdoutFile.toFile())
                    .redirectError(stderrFile.toFile());
            long startNanos = System.nanoTime();
            int exitCode = builder.start().waitFor();
            double elapsedMs = (System.nanoTime() - startNanos) / 1e6;
            String stdout = Files.readString(stdoutFile);
            String stderr = Files.readString(stderrFile);
            if (exitCode != 0) {
                throw new IllegalStateException("Command failed (" + exitCode + "): " + String.join(" ", command)
                        + "\nSTDOUT:\n" + stdout + "\nSTDERR:\n" + stderr);
            }
            return new Result(elapsedMs, stdout, stderr);
        } finally {
            Files.deleteIfExists(stdoutFile);
            Files.deleteIfExists(stderrFile);
        }
    }

    static void runQuietly(Path workingDir, Map<String, String> environment, String... command) throws IOException, InterruptedException {
        builder(workingDir, environment, command).redirectOutput(Redirect.DISCARD).redirectError(Redirect.DISCARD).start().waitFor();
    }

    private static ProcessBuilder builder(Path workingDir, Map<String, String> environment, String... command) {
        ProcessBuilder builder = new ProcessBuilder(command);
        if (workingDir != null) {
            builder.directory(workingDir.toFile());
        }
        builder.environment().putAll(environment);
        return builder;
    }

    static final class Server implements AutoCloseable {

        private static final Duration START_TIMEOUT = Duration.ofSeconds(60);
        private static final int MAX_CAPTURED_CHARS = 8192;

        private final Process process;
        private final int port;
        private final StringBuffer output = new StringBuffer();
        private boolean listening;

        private Server(Process process, int port) {
            this.process = process;
            this.port = port;
        }

        // The server gets a free port in PORT and is ready when that port accepts a connection. What it prints is
        // not used to tell: Gradle holds a running task's output for about two seconds when it is not a terminal.
        static Server start(Path workingDir, Map<String, String> environment, String... command) throws IOException, InterruptedException {
            int port = freePort();
            ProcessBuilder builder = builder(workingDir, environment, command).redirectErrorStream(true);
            builder.environment().put("PORT", Integer.toString(port));
            Server server = new Server(builder.start(), port);
            try {
                server.awaitListening(command);
                server.listening = true;
                return server;
            } finally {
                if (!server.listening) {
                    server.close();
                }
            }
        }

        int port() {
            return port;
        }

        long pid() {
            return process.pid();
        }

        private void awaitListening(String... command) throws InterruptedException {
            drain(new BufferedReader(new InputStreamReader(process.getInputStream(), StandardCharsets.UTF_8)), output);
            long deadlineNanos = System.nanoTime() + START_TIMEOUT.toNanos();
            while (!accepts(port)) {
                if (!process.isAlive() || System.nanoTime() > deadlineNanos) {
                    throw new IllegalStateException("Server did not listen on port " + port + ": " + String.join(" ", command)
                            + "\nOUTPUT:\n" + output);
                }
                Thread.sleep(1);
            }
        }

        private static boolean accepts(int port) {
            try (Socket socket = new Socket()) {
                socket.connect(new InetSocketAddress(InetAddress.getLoopbackAddress(), port), 200);
                return true;
            } catch (IOException refused) {
                return false;
            }
        }

        private static int freePort() throws IOException {
            try (ServerSocket socket = new ServerSocket(0, 1, InetAddress.getLoopbackAddress())) {
                return socket.getLocalPort();
            }
        }

        private static void drain(BufferedReader reader, StringBuffer sink) {
            Thread.ofPlatform().daemon().start(() -> {
                try {
                    for (String line; (line = reader.readLine()) != null; ) {
                        if (sink.length() < MAX_CAPTURED_CHARS) {
                            sink.append(line).append('\n');
                        }
                    }
                } catch (IOException ignored) {
                    // Stream closes when the server process is killed.
                }
            });
        }

        @Override
        public void close() throws IOException {
            try {
                // GradleDaemon starts JavaExec outside the CLI process tree, so find the server by its port,
                // and before anything stops: a server closes its port as soon as it is told to stop.
                List<ProcessHandle> listeners = listening ? listeners(port) : List.of();
                List<ProcessHandle> descendants = process.descendants().toList();
                descendants.forEach(ProcessHandle::destroy);
                process.destroy();
                if (!process.waitFor(5, TimeUnit.SECONDS)) {
                    descendants.forEach(ProcessHandle::destroyForcibly);
                    process.destroyForcibly().waitFor(5, TimeUnit.SECONDS);
                }
                // The next sample must not start while this server is still shutting down.
                for (ProcessHandle listener : listeners) {
                    listener.destroy();
                    try {
                        listener.onExit().get(5, TimeUnit.SECONDS);
                    } catch (TimeoutException | ExecutionException stillRunning) {
                        listener.destroyForcibly();
                    }
                }
            } catch (InterruptedException interrupted) {
                Thread.currentThread().interrupt();
            }
        }

        private static List<ProcessHandle> listeners(int port) throws IOException, InterruptedException {
            Process lsofProcess = new ProcessBuilder("lsof", "-tiTCP:" + port, "-sTCP:LISTEN")
                    .redirectError(Redirect.DISCARD)
                    .start();
            String pidOutput = new String(lsofProcess.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
            lsofProcess.waitFor();
            return pidOutput.lines()
                    .map(String::strip)
                    .filter(pid -> !pid.isEmpty())
                    .flatMap(pid -> ProcessHandle.of(Long.parseLong(pid)).stream())
                    .toList();
        }
    }
}
