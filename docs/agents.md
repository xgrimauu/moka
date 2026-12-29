# Building Java applications and libraries with Moka

Use this guide inside a Java project that uses `moka`. Start with the project's own instructions and `moka.toml`. If you're changing the Moka toolchain itself, follow [CONTRIBUTING.md](../CONTRIBUTING.md).

## Installing `moka`

Check `moka version` for JDK 25. In the [managed JDK prototype](../README.md#quick-start), the installer runs `moka setup`. Run it yourself for a standalone binary, or use `moka setup --offline` to check readiness. Use `moka run app.jar` to launch a packaged app. Leave `MOKA_JAVA_HOME` unset unless you need a specific JDK 25.

The [published v0.4.0 release](../README.md#published-release) requires an existing JDK 25. On Linux, set `MOKA_JAVA_HOME` to its directory. On macOS:

```sh
export MOKA_JAVA_HOME="$(/usr/libexec/java_home -F -v 25)"
moka version
```

## Opening or creating a Java project

Starting from scratch? In an **existing empty directory**, use `moka init`. To create a **new directory**, use `moka new my-app` from its parent. Both generate `src/main/Main.java` with a complete hello-world class. Read that file and replace its contents when writing your app. Never append imports below the generated class.

1. Read `moka.toml` first. It tells you the Java release, main class, dependencies, test dependencies, annotation processors, and lint rules.
2. Never create `build.gradle`, `build.gradle.kts`, `settings.gradle`, `pom.xml`, or `gradlew`.
3. Never create `src/main/java/com/org/project/` directories. Packages start directly under `src/main/` and `src/test/`.
4. Never add `org.projectlombok:lombok`. `moka` rejects Lombok explicitly. Use Java records, explicit constructors, and standard JSR-269 processors only when earned.
5. Never edit `moka.lock` by hand. Run `moka add` or `moka sync` instead.
6. Never invoke `javac` directly for project builds. Use `moka run`, `moka build`, `moka test`, and `moka lint`.

## Default Java reflexes to override

| Default Java reflex | Idiomatic `moka` alternative |
| --- | --- |
| `src/main/java/com/company/app/Order.java` | `src/main/orders/Order.java` with `org = "com.company"` in `moka.toml` |
| `@SpringBootApplication` and classpath scanning | Plain `public static void main` that wires constructors top to bottom |
| `@Service`, `@Repository`, `@Component`, `@Autowired`, `@Bean` | Plain classes with constructor arguments and explicit instantiation in `main` |
| `OrderService` interface with one `OrderServiceImpl` | Concrete `OrderService` class; add an interface only with a second implementation |
| `AbstractBaseController`, `*Handler`, `*Strategy`, `*Factory` | Plain top-to-bottom methods, records, and sealed interfaces with `switch` |
| Lombok `@Data`, `@Value`, `@Builder`, `@RequiredArgsConstructor`, `@Slf4j` | Java 25 `record`, explicit constructor, and `LoggerFactory.getLogger` or `System.err` |
| `@RestController`, `@GetMapping`, `@RequestBody` | `moka-web` domain controllers returning immutable `Routes` via `Routes.of` |
| Mixing routes, auth, error mapping, and server setup in one class | Domain controllers return `Routes`; `main` owns `ServerConfig`, `Middleware`, `ErrorPolicy`, and `MokaServer.start` |
| `@Valid` with `jakarta.validation` and Hibernate Validator | Plain validator methods throwing `BadRequestException` or compact record constructors |
| `@FeignClient` or `RestTemplate` | `java.net.http.HttpClient` inside a plain client class |
| `@Scheduled` | `ScheduledThreadPoolExecutor` with daemon platform or virtual threads |
| Spring Data Mongo or JPA repositories | Direct `MongoDatabase` or JDBC queries with explicit mapping |
| JUnit 5, Mockito, and `@SpringBootTest` for simple unit tests | Stage 1 zero-dependency `void test*()` methods with `assert` and in-memory `HttpApp.handle` |
| ArchUnit with JUnit 5 | [moka-arch](https://github.com/xgrimauu/moka-arch) in plain `void test*()` methods |

## Standard project layout

```text
orders-api/
  moka.toml
  moka.lock
  src/
    main/
      Main.java
      orders/
        Order.java
        OrderRepository.java
        OrderService.java
        OrderController.java
      resources/
        logback.xml
    test/
      orders/
        OrderControllerTest.java
        ArchitectureTest.java
      resources/
        test.properties
```

A typical `moka.toml`:

```toml
org = "com.example"
name = "orders-api"
java = 25
main = "Main"

[dependencies]
moka-web = "github.com/xgrimauu/moka-web@v0.4.0"

[test.dependencies]
moka-arch = "github.com/xgrimauu/moka-arch@v0.2.0"

[processors]
"io.avaje:avaje-jsonb-generator" = "3.17"

[lint]
unused-import = "error"
wildcard-import = "error"
rawtypes = "error"
```

Add `[test.maven]` with `"org.junit.jupiter:junit-jupiter" = "5.11.4"` only when migrating an existing JUnit 5 suite or when you genuinely need JUnit features like `@ParameterizedTest` or existing JUnit extensions.

Add `native-access = true` next to `main` only when a dependency loads native code, such as `org.xerial:sqlite-jdbc`, and `moka run` prints `WARNING: A restricted method`. `moka run` and `moka test` then pass `--enable-native-access=ALL-UNNAMED`, and `moka build` writes `Enable-Native-Access: ALL-UNNAMED` into the JAR manifest. Do not pass `--jvm-arg --enable-native-access=ALL-UNNAMED` by hand. The key applies only to the project you run, test or build, never through a dependency's `moka.toml`.

## JSON echo service

`ServerConfig.defaults()` encodes and decodes JSON with [avaje-jsonb](https://avaje.io/jsonb/) as of `moka-web` v0.4.0. Its annotation processor generates an adapter for every `@Json` record at compile time, and it cannot generate adapters for classes in the default package. Use Moka 0.4.1 or newer. Use a custom `JsonCodec` if you need other serialization rules.

From an existing empty directory:

```sh
moka init
moka add github.com/xgrimauu/moka-web@v0.4.0
moka add --processor io.avaje:avaje-jsonb-generator:3.17
```

Delete the generated `src/main/Main.java`, create `src/main/echo/Main.java` and set `main = "echo.Main"` in `moka.toml`. Keep `app()` so the server and tests share the same routes:

```java
package echo;

import io.avaje.jsonb.Json;
import java.io.IOException;
import web.HttpApp;
import web.MokaServer;
import web.Response;
import web.Routes;
import web.ServerConfig;

public final class Main {
    @Json
    public record Message(String text) {}

    static HttpApp app() {
        var config = ServerConfig.defaults().withHost("127.0.0.1").withPort(8097);
        var routes = Routes.of(Routes.post("/echo", req -> Response.ok(req.body(Message.class))));
        return HttpApp.of(config, routes);
    }

    public static void main(String[] args) throws IOException {
        MokaServer.start(app());
    }
}
```

Create `src/test/echo/EchoTest.java`. `HttpApp.handle` runs the handler in memory. `Router` only matches routes. Use `withJsonBody` to test decoding. The body of `Response.Json` is still a Java object here.

```java
package echo;

import web.Request;
import web.Response;

class EchoTest {
    void testEcho() {
        var request = Request.post("/echo").withJsonBody("{\"text\":\"hello\"}");
        var response = Main.app().handle(request);
        assert response.status() == 200 : response;
        assert response instanceof Response.Json json && json.body().equals(new Main.Message("hello"));
    }

    void testMalformedJson() {
        var response = Main.app().handle(Request.post("/echo").withJsonBody("{"));
        assert response.status() == 400 : response;
    }
}
```

`moka test` discovers `testEcho` and enables assertions. It runs `void test*()` tests at the same time on threads, and two methods of one class can overlap. Keep state in the test instance, never in static fields, and do not swap `System.out` or `System.err`, set system properties, or use fixed file names and ports. For a suite that cannot follow this, set `threads = 1` under `[test]` in `moka.toml`.

After it passes, start the service:

```sh
moka test && moka run
```

In another terminal, expect HTTP 200 and `{"text":"hello"}`:

```sh
curl -i -H 'Content-Type: application/json' -d '{"text":"hello"}' http://127.0.0.1:8097/echo
```

## Agent CLI workflow

Prefer `--json` and scoped flags to keep context small and parse results deterministically:

```sh
# Check dependencies and inspect which ones use java.lang.reflect
moka deps --json

# Lint only the file you edited in src/main or src/test, or lint the whole project strictly
moka lint --file src/main/Main.java --json
moka lint --strict --json

# Run one targeted test during iteration, then run the full suite
moka test --filter EchoTest#testEcho --json
moka test --json --timing

# Build the final executable fat JAR
moka build --timing

# Start this project from clean
moka clean
```

To start one project from clean, run `moka clean` in it: the next `run`, `build` or `test` recompiles its `src/main` and `src/test`. Dependencies, other projects and the compiler worker stay. Two limits: outputs built with an explicit `--release` stay, and an output that an identical checkout or a project depending on this one shares is removed too, so that project recompiles it once. Do not use `moka clean --all-projects` or `moka clean --all` for this: they remove the build outputs of every project on the machine and stop the compiler worker that other Moka sessions share.

## Checklist before finishing a change

1. Are all source files directly under `src/main/` and `src/test/` without `src/main/java/com/...` nesting?
2. Is every dependency wired explicitly through constructors rather than annotations or reflection?
3. Did you avoid single-implementation interfaces, Lombok, and unused wrapper classes?
4. Do `moka lint --strict` and `moka test` pass with zero warnings and zero failures?
5. Are test-only libraries placed in `[test.dependencies]` or `[test.maven]` so they stay out of production fat JARs?
6. Did you run `moka deps` to confirm no unexpected reflective dependency entered `[maven]`?
