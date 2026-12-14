package com.example.zbar;

/** Run in a child JVM by the tests: one check against a URL with a key, so the JDK's logs can be read. */
public final class LogProbe {
    private LogProbe() {}

    public static void main(String[] args) {
        try (Client z = Client.create(args[0], args[1])) {
            z.check(Zbar.user("a").can("view").on("document", "x"));
        } catch (ZbarException e) {
            System.err.println("LOGPROBE " + e.getMessage());
        }
    }
}
