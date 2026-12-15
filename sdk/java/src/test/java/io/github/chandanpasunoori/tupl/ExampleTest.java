package io.github.chandanpasunoori.tupl;

import static org.junit.jupiter.api.Assertions.*;

import java.nio.charset.StandardCharsets;
import java.util.Map;
import org.junit.jupiter.api.Test;

/** The examples run against a real server, so they can't rot. */
class ExampleTest {
    @Test
    void quickstart() throws Exception {
        try (Support.Server s = Support.start(Map.of())) {
            ProcessBuilder pb = new ProcessBuilder(System.getenv("TUPL_JAVA_HOME") + "/bin/java", "-cp", System.getProperty("java.class.path"),
                    "io.github.chandanpasunoori.tupl.examples.Quickstart");
            pb.environment().put("TUPL_URL", s.url);
            pb.environment().put("TUPL_KEY", s.keys.get("admin"));
            Process p = pb.redirectErrorStream(true).start();
            String out = new String(p.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
            assertEquals(0, p.waitFor(), out);
            assertEquals("alice can edit readme: true\nbob can edit readme: false\ncarol can edit readme: false\nbob can view document:readme\n", out);
        }
    }
}
