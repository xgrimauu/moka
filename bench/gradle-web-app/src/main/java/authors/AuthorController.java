package authors;

import org.springframework.http.HttpStatus;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.ResponseStatus;
import org.springframework.web.bind.annotation.RestController;

@RestController
class AuthorController {

    private final AuthorService authors;

    AuthorController(AuthorService authors) {
        this.authors = authors;
    }

    @GetMapping("/get")
    AuthorProfile currentAuthor() {
        return authors.currentAuthor();
    }

    @PostMapping("/authors")
    @ResponseStatus(HttpStatus.CREATED)
    AuthorProfile createAuthor(@RequestBody NewAuthor author) {
        return new AuthorProfile(author.name());
    }
}
