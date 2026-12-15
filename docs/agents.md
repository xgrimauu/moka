# Writing Java for `moka` as a coding agent

Most public Java repositories use Gradle or Maven, Spring Boot, Lombok, Hibernate, and Mockito. Coding agents inherit those defaults from training data and apply them even when a project uses `moka`.

This guide overrides those reflexes so you write fast, idiomatic Java 25 code for `moka` repositories without pulling in legacy enterprise boilerplate.

## Installing `moka`

If `moka` is not on `PATH` on a macOS or Linux machine with JDK 17 or newer, install the prebuilt static binary:

```sh
curl -fsSL https://raw.githubusercontent.com/xgrimauu/moka/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
```

## First rules when entering a `moka` repository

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

A typical `moka.toml` stays under 20 lines:

```toml
org = "com.example"
name = "orders-api"
java = 25
main = "Main"

[dependencies]
moka-web = "github.com/xgrimauu/moka-web@v0.1.0"

[test.dependencies]
moka-arch = "github.com/xgrimauu/moka-arch@v0.1.0"

[lint]
unused-import = "error"
wildcard-import = "error"
rawtypes = "error"
```

Add `[test.maven]` with `"org.junit.jupiter:junit-jupiter" = "5.11.4"` only when migrating an existing JUnit 5 suite or when you genuinely need JUnit features like `@ParameterizedTest` or existing JUnit extensions.

## Canonical `moka-web` and wiring pattern

Keep domain controllers focused on HTTP extraction and calling domain services. Never import `MokaServer`, `ServerConfig`, `ErrorPolicy`, or authentication middleware inside a domain controller.

```java
// src/main/orders/OrderController.java
package orders;

import web.BadRequestException;
import web.Request;
import web.Response;
import web.Routes;

import static web.Routes.get;
import static web.Routes.post;

public final class OrderController {

    private final OrderService orderService;

    public OrderController(OrderService orderService) {
        this.orderService = orderService;
    }

    public Routes routes() {
        return Routes.of(
            get("/api/v1/orders/{id}", this::getOrder),
            post("/api/v1/orders", this::createOrder)
        );
    }

    private Response getOrder(Request request) {
        return Response.okOrNotFound(orderService.findById(request.pathParam("id")));
    }

    private Response createOrder(Request request) {
        String dealerId = request.header("X-Dealer-Id").notBlank();
        CreateOrderRequest body = request.body(CreateOrderRequest.class, OrderController::validate);
        return Response.created(orderService.create(dealerId, body));
    }

    private static void validate(CreateOrderRequest request) {
        if (request.sku() == null || request.sku().isBlank()) {
            throw new BadRequestException("sku must not be blank");
        }
    }
}
```

Wire operational config, global middleware, scoped middleware, error policy, and domain route registration once in `Main.java`:

```java
// src/main/Main.java
import orders.OrderController;
import orders.OrderService;
import web.BadRequestException;
import web.ErrorPolicy;
import web.MokaServer;
import web.Response;
import web.Router;
import web.Routes;
import web.ServerConfig;

import java.time.Duration;

import static web.Routes.get;

public final class Main {

    public static void main(String[] args) throws Exception {
        OrderService orderService = new OrderService();
        OrderController orderController = new OrderController(orderService);

        ErrorPolicy errors = (request, error) -> switch (error) {
            case BadRequestException bad -> Response.problem(400, "Bad Request", bad.getMessage());
            default -> null; // falls back to moka-web defaults including 413 and 500
        };

        ServerConfig config = ServerConfig.defaults(jsonCodec)
            .withPort(8080)
            .withShutdownGrace(Duration.ofSeconds(5))
            .withErrorPolicy(errors);

        Router router = Router.of(
            Routes.of(get("/health", req -> Response.rawJson(200, "{\"status\":\"UP\"}"))),
            orderController.routes().with(dealerAuthMiddleware)
        );

        MokaServer server = MokaServer.start(config, router);
        Runtime.getRuntime().addShutdownHook(new Thread(server::stop, "shutdown"));
    }
}
```

## Canonical testing pattern

Start with zero-dependency Stage 1 `void test*()` methods in `src/test`. `moka test` always enables `-ea`, runs without reflection, and executes cached suites in roughly 40 milliseconds.

Test HTTP routes directly through `HttpApp.handle(Request)` with no listening socket and no mocking framework:

```java
// src/test/orders/OrderControllerTest.java
package orders;

import web.HttpApp;
import web.Request;
import web.Response;
import web.Router;
import web.ServerConfig;

class OrderControllerTest {

    void testCreateOrderRejectsBlankSku() {
        OrderController controller = new OrderController(new OrderService());
        HttpApp app = HttpApp.of(ServerConfig.defaults(), Router.of(controller.routes()));

        Response response = app.handle(
            Request.post("/api/v1/orders", new CreateOrderRequest("  "))
                .withHeader("X-Dealer-Id", "dealer-1")
        );

        assert response.status() == 400 : "expected 400, got " + response.status();
    }
}
```

Use [moka-arch](https://github.com/xgrimauu/moka-arch) in `src/test` to enforce package boundaries and prevent controllers from leaking domain types in responses:

```java
// src/test/orders/ArchitectureTest.java
package orders;

import arch.Arch;

class ArchitectureTest {

    private static final Arch ARCH = Arch.of(OrderController.class);

    void testControllersDoNotReturnDomainTypes() {
        ARCH.classesIn("..controller..")
            .publicMethods()
            .mustNotReturn("..domain..")
            .check();
    }
}
```

## Agent CLI workflow

Prefer `--json` and scoped flags to keep context small and parse results deterministically:

```sh
# Check dependencies and inspect which ones use java.lang.reflect
moka deps --json

# Lint only the file you edited, or lint the whole project strictly
moka lint --file src/main/orders/OrderController.java --json
moka lint --strict --json

# Run one targeted test during iteration, then run the full suite
moka test --filter OrderControllerTest#testCreateOrderRejectsBlankSku --json
moka test --json --timing

# Build the final executable fat JAR
moka build --timing
```

## Checklist before finishing a change

1. Are all source files directly under `src/main/` and `src/test/` without `src/main/java/com/...` nesting?
2. Is every dependency wired explicitly through constructors rather than annotations or reflection?
3. Did you avoid single-implementation interfaces, Lombok, and unused wrapper classes?
4. Do `moka lint --strict` and `moka test` pass with zero warnings and zero failures?
5. Are test-only libraries placed in `[test.dependencies]` or `[test.maven]` so they stay out of production fat JARs?
6. Did you run `moka deps` to confirm no unexpected reflective dependency entered `[maven]`?
