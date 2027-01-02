package authors;

import io.avaje.jsonb.Json;

@Json
public record NewAuthor(String name) {

    public NewAuthor {
        if (name == null || name.isBlank()) {
            throw new IllegalArgumentException("name must not be blank");
        }
    }
}
