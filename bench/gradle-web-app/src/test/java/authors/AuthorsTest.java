package authors;

import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.content;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.webmvc.test.autoconfigure.WebMvcTest;
import org.springframework.http.MediaType;
import org.springframework.test.web.servlet.MockMvc;

@WebMvcTest(AuthorController.class)
class AuthorsTest {

    private static final int REV = 0;

    @Autowired
    private MockMvc mvc;

    @Test
    void currentAuthor() throws Exception {
        mvc.perform(get("/get"))
                .andExpect(status().isOk())
                .andExpect(content().string("{\"author\":\"John Doe\"}"));
    }

    @Test
    void createAuthor() throws Exception {
        mvc.perform(post("/authors").contentType(MediaType.APPLICATION_JSON).content("{\"name\":\"Ada\"}"))
                .andExpect(status().isCreated())
                .andExpect(content().string("{\"author\":\"Ada\"}"));
    }

    @Test
    void blankNameIsRejected() throws Exception {
        mvc.perform(post("/authors").contentType(MediaType.APPLICATION_JSON).content("{\"name\":\" \"}"))
                .andExpect(status().isBadRequest());
    }

    @Test
    void malformedJsonIsRejected() throws Exception {
        mvc.perform(post("/authors").contentType(MediaType.APPLICATION_JSON).content("{\"name\":"))
                .andExpect(status().isBadRequest());
    }
}
