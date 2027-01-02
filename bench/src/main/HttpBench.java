package bench;

import java.io.IOException;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.net.http.HttpResponse.BodyHandlers;
import java.time.Duration;

final class HttpBench {

    static final String EXPECTED_BODY = "{\"author\":\"John Doe\"}";

    private static final Duration TIMEOUT = Duration.ofSeconds(5);
    private static final HttpClient CLIENT = HttpClient.newBuilder()
            .version(HttpClient.Version.HTTP_1_1)
            .connectTimeout(TIMEOUT)
            .build();

    record Latency(double firstMs, double p50Ms, double p95Ms, double p99Ms, double meanMs, double requestsPerSecond) {

        String format() {
            return "first=%.2fms  p50=%.3fms  p95=%.3fms  p99=%.3fms  mean=%.3fms  (%.0f req/s)"
                    .formatted(firstMs, p50Ms, p95Ms, p99Ms, meanMs, requestsPerSecond);
        }
    }

    private HttpBench() {}

    static void getOk(int port) throws IOException, InterruptedException {
        send(request(port));
    }

    // The two servers take turns request by request, so both meet the same client. Measured one after the
    // other, the second server got a client the first had warmed up and looked faster.
    static Latency[] measureInTurns(int mokaPort, int gradlePort, int warmupCount, int sampleCount) throws IOException, InterruptedException {
        HttpRequest[] requests = {request(mokaPort), request(gradlePort)};
        double[] firstMs = {timedSend(requests[0]), timedSend(requests[1])};

        for (int i = 0; i < warmupCount; i++) {
            send(requests[0]);
            send(requests[1]);
        }

        double[][] latencies = new double[2][sampleCount];
        for (int i = 0; i < sampleCount; i++) {
            int first = i % 2;
            latencies[first][i] = timedSend(requests[first]);
            latencies[1 - first][i] = timedSend(requests[1 - first]);
        }

        Latency[] results = new Latency[2];
        for (int server = 0; server < 2; server++) {
            double[] sortedLatencies = Stats.sorted(latencies[server]);
            double meanMs = Stats.mean(sortedLatencies);
            results[server] = new Latency(
                    firstMs[server],
                    Stats.percentile(sortedLatencies, 0.50),
                    Stats.percentile(sortedLatencies, 0.95),
                    Stats.percentile(sortedLatencies, 0.99),
                    meanMs,
                    1000 / meanMs);
        }
        return results;
    }

    private static double timedSend(HttpRequest request) throws IOException, InterruptedException {
        long startNanos = System.nanoTime();
        send(request);
        return (System.nanoTime() - startNanos) / 1e6;
    }

    private static HttpRequest request(int port) {
        return HttpRequest.newBuilder(URI.create("http://127.0.0.1:" + port + "/get")).timeout(TIMEOUT).GET().build();
    }

    private static void send(HttpRequest request) throws IOException, InterruptedException {
        HttpResponse<String> response = CLIENT.send(request, BodyHandlers.ofString());
        if (response.statusCode() != 200 || !EXPECTED_BODY.equals(response.body())) {
            throw new IllegalStateException("Unexpected /get response: " + response.statusCode() + " " + response.body());
        }
    }
}
