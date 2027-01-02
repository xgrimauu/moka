package authors;

import java.io.IOException;
import web.HttpApp;
import web.MokaServer;
import web.Response;
import web.Routes;
import web.ServerConfig;

public final class Main {

    private Main() {}

    static HttpApp app() {
        String port = System.getenv("PORT");
        ServerConfig config = ServerConfig.defaults().withHost("127.0.0.1").withPort(port == null ? 8080 : Integer.parseInt(port));
        AuthorService authors = new AuthorService();
        return HttpApp.of(config, Routes.of(
                Routes.get("/get", request -> Response.ok(authors.currentAuthor())),
                Routes.post("/authors", request -> Response.created(new AuthorProfile(request.body(NewAuthor.class).name())))));
    }

    public static void main(String[] args) throws IOException {
        MokaServer server = MokaServer.start(app());
        System.out.println("Listening on http://127.0.0.1:" + server.port());
        System.out.flush();
    }
}
