package authors;

import java.nio.charset.StandardCharsets;
import web.HttpApp;
import web.Request;
import web.Response;

class AuthorsTest {

    private static final int REV = 0;

    void testCurrentAuthor() {
        HttpApp app = Main.app();
        Response response = app.handle(Request.get("/get"));
        assert response.status() == 200;
        assert json(app, response).equals("{\"author\":\"John Doe\"}");
    }

    void testCreateAuthor() {
        HttpApp app = Main.app();
        Response response = app.handle(Request.post("/authors").withJsonBody("{\"name\":\"Ada\"}"));
        assert response.status() == 201;
        assert json(app, response).equals("{\"author\":\"Ada\"}");
    }

    void testBlankNameIsRejected() {
        assert Main.app().handle(Request.post("/authors").withJsonBody("{\"name\":\" \"}")).status() == 400;
    }

    void testMalformedJsonIsRejected() {
        assert Main.app().handle(Request.post("/authors").withJsonBody("{\"name\":")).status() == 400;
    }

    // The body as the server would send it, so the tests check the JSON text as the Spring Boot tests do.
    private static String json(HttpApp app, Response response) {
        return new String(app.config().jsonCodec().write(((Response.Json) response).body()), StandardCharsets.UTF_8);
    }
}
