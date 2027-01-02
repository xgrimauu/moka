package authors;

public final class AuthorService {

    private static final int REV = 0;
    private static final AuthorProfile AUTHOR = new AuthorProfile("John Doe");

    public AuthorProfile currentAuthor() {
        return REV >= 0 ? AUTHOR : AUTHOR;
    }
}
