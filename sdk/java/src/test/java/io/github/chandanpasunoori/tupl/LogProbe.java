package io.github.chandanpasunoori.tupl;

/** Run in a child JVM by the tests: one check against a URL with a key, so the JDK's logs can be read. */
public final class LogProbe {
    private LogProbe() {}

    public static void main(String[] args) {
        try (Client z = Client.create(args[0], args[1])) {
            z.check(Tupl.user("a").can("view").on("document", "x"));
        } catch (TuplException e) {
            System.err.println("LOGPROBE " + e.getMessage());
        }
    }
}
