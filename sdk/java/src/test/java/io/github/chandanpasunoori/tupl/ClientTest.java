package io.github.chandanpasunoori.tupl;

import static io.github.chandanpasunoori.tupl.Tupl.*;
import static org.junit.jupiter.api.Assertions.*;

import io.github.chandanpasunoori.tupl.Support.Fake;
import io.github.chandanpasunoori.tupl.Support.Raw;
import io.github.chandanpasunoori.tupl.Support.Reply;
import java.io.IOException;
import java.io.OutputStream;
import java.io.PrintWriter;
import java.io.StringWriter;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.function.Consumer;
import java.util.function.IntFunction;
import org.junit.jupiter.api.Test;
import tools.jackson.databind.JsonNode;

class ClientTest {
    static final String KEY = "tupl_THISKEYMUSTNEVERBEPRINTED";
    static final CheckRequest ALICE_EDITS = user("alice").can("edit").on("document", "readme");
    static final Relationship REL = user("a").as("owner").on("document", "x");

    static Client client(String url) {
        return Client.builder(url).key(KEY).retryBackoff(Duration.ofMillis(1)).build();
    }

    static Reply ok() {
        return Reply.json(200, "{\"result\":\"RESULT_HAS_PERMISSION\",\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"}],\"writtenAt\":\"tok\"}");
    }

    static Reply unavailable() {
        return Reply.json(503, "{\"code\":\"unavailable\",\"message\":\"down\"}");
    }

    static Reply aborted() {
        return Reply.json(409, "{\"code\":\"aborted\",\"message\":\"schema changed\"}").with("Tupl-Error-Reason", "schema_changed");
    }

    static TuplException fails(Runnable r) {
        return assertThrows(TuplException.class, r::run);
    }

    /** Only RESULT_HAS_PERMISSION allows, whatever allowed says: an unknown name, an unknown number and a missing result are denials. */
    @Test
    void denyUnlessExplicit() throws Exception {
        for (String result : new String[] {"\"RESULT_UNSPECIFIED\"", "\"RESULT_CONDITIONAL\"", "\"RESULT_NO_PERMISSION\"", "\"RESULT_SURPRISE\"", "7", null}) {
            String item = result == null ? "{\"allowed\":true}" : "{\"result\":" + result + ",\"allowed\":true}";
            try (Fake f = new Fake((n, r) -> Reply.json(200, r.path().endsWith("/BulkCheck") ? "{\"results\":[" + item + "," + item + "]}" : item));
                    Client z = client(f.url)) {
                assertFalse(z.check(ALICE_EDITS), "check with " + result);
                assertNotEquals(Result.ALLOWED, z.decide(ALICE_EDITS).result(), "decide with " + result);
                assertFalse(z.explain(ALICE_EDITS).allowed(), "explain with " + result);
                assertEquals(List.of(false, false), z.checkAll(List.of(ALICE_EDITS, ALICE_EDITS)), "checkAll with " + result);
            }
        }
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{\"result\":\"RESULT_HAS_PERMISSION\"}")); Client z = client(f.url)) {
            assertTrue(z.check(ALICE_EDITS));
            assertEquals(Result.ALLOWED, z.decide(ALICE_EDITS).result());
        }
    }

    /** Another system's decision is sent only when it was given: false is a decision too, so an unset one must not go out as false. */
    @Test
    void legacyDecisionIsSentOnlyWhenSet() throws Exception {
        String yes = "{\"result\":\"RESULT_HAS_PERMISSION\"}";
        try (Fake f = new Fake((n, r) -> Reply.json(200, r.path().endsWith("/BulkCheck")
                        ? "{\"results\":[" + String.join(",", java.util.Collections.nCopies(Support.JSON.readTree(r.body()).get("items").size(), yes)) + "]}"
                        : yes));
                Client z = client(f.url)) {
            assertTrue(z.check(ALICE_EDITS.comparedWith(true)));
            assertTrue(z.check(ALICE_EDITS.comparedWith(false)));
            assertTrue(z.check(ALICE_EDITS));
            assertEquals(List.of(true, true, true), z.checkAll(List.of(ALICE_EDITS.comparedWith(true), ALICE_EDITS.comparedWith(false), ALICE_EDITS)));
            List<Object> sent = new ArrayList<>();
            for (Support.Got g : f.got) {
                JsonNode b = Support.JSON.readTree(g.body());
                if (g.path().endsWith("/BulkCheck")) {
                    List<Object> items = new ArrayList<>();
                    b.get("items").forEach(it -> items.add(legacy(it)));
                    sent.add(items);
                } else {
                    sent.add(legacy(b));
                }
            }
            assertEquals(List.of(true, false, "unset", List.of(true, false, "unset")), sent);
            assertNull(ALICE_EDITS.legacyAllowed(), "comparedWith changed the check it was called on");
        }
    }

    static Object legacy(JsonNode b) {
        return b.has("legacyAllowed") ? (Object) b.get("legacyAllowed").booleanValue() : "unset";
    }

    /** The key appears in no printed form of a client, a builder or an error. */
    @Test
    void keyNeverPrinted() throws Exception {
        List<String> printed = new ArrayList<>();
        try (Fake denied = new Fake((n, r) -> Reply.json(401, "{\"code\":\"unauthenticated\",\"message\":\"no such key\"}"));
                Fake lost = new Fake((n, r) -> unavailable());
                Raw slow = new Raw(s -> sleep(2000));
                Client z = client(denied.url)) {
            printed.add(z.toString());
            printed.add(z.using(full()).toString());
            printed.add(Client.builder(denied.url).key(KEY).toString());
            List<TuplException> errs = new ArrayList<>();
            errs.add(fails(() -> z.check(ALICE_EDITS)));
            errs.add(fails(() -> client(lost.url).grant(REL)));
            errs.add(fails(() -> Client.builder(slow.url).key(KEY).timeout(Duration.ofMillis(50)).build().check(ALICE_EDITS)));
            errs.add(fails(() -> z.withDeadline(Instant.now()).check(ALICE_EDITS)));
            String down = "http://127.0.0.1:" + Support.closedPort();
            errs.add(fails(() -> client(down).check(ALICE_EDITS)));
            for (TuplException e : errs) {
                StringWriter trace = new StringWriter();
                e.printStackTrace(new PrintWriter(trace));
                printed.add(e.toString());
                printed.add(e.getMessage());
                printed.add(trace.toString());
            }
            for (String p : printed) {
                assertFalse(p.contains("THISKEY"), "the key is printed: " + p);
            }
            // It is sent, though.
            assertEquals("Bearer " + KEY, denied.got.getFirst().header("Authorization"));
        }
    }

    /**
     * The JDK's own header logging, which is off unless asked for, prints every request header, the key included.
     * The README says so; this keeps that true, and shows the key isn't logged without it.
     */
    @Test
    void jdkHeaderLoggingPrintsTheKey() throws Exception {
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{\"result\":\"RESULT_HAS_PERMISSION\"}"))) {
            for (boolean logging : new boolean[] {false, true}) {
                List<String> cmd = new ArrayList<>(List.of(System.getenv("TUPL_JAVA_HOME") + "/bin/java"));
                if (logging) {
                    cmd.add("-Djdk.httpclient.HttpClient.log=headers");
                }
                cmd.addAll(List.of("-cp", System.getProperty("java.class.path"), "io.github.chandanpasunoori.tupl.LogProbe", f.url, KEY));
                Process p = new ProcessBuilder(cmd).redirectErrorStream(true).start();
                String out = new String(p.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
                assertEquals(0, p.waitFor(), out);
                assertEquals(logging, out.contains(KEY), "with jdk.httpclient.HttpClient.log=headers " + (logging ? "on" : "off") + ":\n" + out);
            }
            assertEquals(2, f.count());
        }
    }

    record Call(String name, Consumer<Client> run) {}

    static final List<Call> READS = List.of(new Call("check", z -> z.check(ALICE_EDITS)), new Call("checkAll", z -> z.checkAll(List.of(ALICE_EDITS))));

    static final List<Call> WRITES = List.of(
            new Call("touch", z -> z.grant(REL)),
            new Call("delete", z -> z.revoke(REL)),
            new Call("create", z -> z.write(create(REL))),
            new Call("require", z -> z.write(touch(REL), require(match("document", "x", "owner")))),
            new Call("forbid", z -> z.write(touch(REL), forbid(match("document", "x", "owner")))),
            new Call("ensure", z -> z.write(delete(REL), ensure(match("document", "x", "owner")))),
            new Call("schema", z -> z.writeSchema("definition user {}", SchemaOptions.NONE)));

    /** One retry case: the reply to the nth request, the requests the server must get, and whether the call succeeds. */
    static void run(Call c, IntFunction<Reply> reply, int received, boolean succeeds, String outcome) throws Exception {
        try (Fake f = new Fake((n, r) -> reply.apply(n)); Client z = client(f.url)) {
            boolean ok = true;
            try {
                c.run().accept(z);
            } catch (TuplException e) {
                ok = false;
            }
            assertEquals(List.of(received, succeeds), List.of(f.count(), ok), c.name() + " " + outcome);
        }
    }

    @Test
    void readRetries() throws Exception {
        for (Call c : READS) {
            run(c, n -> n <= 2 ? unavailable() : ok(), 3, true, "recovers from unavailable");
            run(c, n -> unavailable(), 3, false, "gives up after 3");
            run(c, n -> n <= 1 ? aborted() : ok(), 2, true, "retries aborted");
            run(c, n -> Reply.json(403, "{\"code\":\"permission_denied\",\"message\":\"no\"}"), 1, false, "doesn't retry permission denied");
        }
    }

    @Test
    void writeRetries() throws Exception {
        for (Call c : WRITES) {
            // The server applied the write and the reply was lost: a retry
            // could undo a revoke made in between.
            run(c, n -> unavailable(), 1, false, "isn't retried after an unknown outcome");
            run(c, n -> n <= 1 ? aborted() : ok(), 2, true, "is retried after aborted for a schema change");
            run(c, n -> Reply.json(409, "{\"code\":\"aborted\",\"message\":\"x\"}"), 1, false, "isn't retried after an aborted without the reason");
        }
    }

    /**
     * The JDK retries a connection that failed before anything was sent, inside one send. How many lookups one send
     * makes, against url, so the tests can tell its retries from the client's.
     */
    static int jdkLookupsPerSend(String url) throws Exception {
        TestResolver.lookups.set(0);
        TestResolver.refuse.set(1000);
        try (java.net.http.HttpClient h = java.net.http.HttpClient.newBuilder().version(java.net.http.HttpClient.Version.HTTP_1_1).build()) {
            h.send(java.net.http.HttpRequest.newBuilder(java.net.URI.create(url)).POST(java.net.http.HttpRequest.BodyPublishers.noBody()).build(),
                    java.net.http.HttpResponse.BodyHandlers.discarding());
        } catch (IOException e) {
            // refused, as meant
        }
        TestResolver.refuse.set(0);
        return TestResolver.lookups.get();
    }

    /** A connection never made (here, a refused lookup) means nothing was sent: reads and writes alike are sent again. */
    @Test
    void neverSentIsRetried() throws Exception {
        List<Call> all = new ArrayList<>(READS);
        all.addAll(WRITES);
        for (Call c : all) {
            try (Fake f = new Fake((n, r) -> ok())) {
                String url = "http://count.tupl.test:" + f.url.substring(f.url.lastIndexOf(':') + 1);
                int perSend = jdkLookupsPerSend(url);
                try (Client z = client(url)) {
                    // Refuse every lookup of the client's first send: only its own retry gets through.
                    TestResolver.lookups.set(0);
                    TestResolver.refuse.set(perSend);
                    c.run().accept(z);
                    assertEquals(List.of(perSend + 1, 1), List.of(TestResolver.lookups.get(), f.count()), c.name() + ": lookups and requests");
                }
            }
        }
    }

    /** A write to a closed port was never sent, so the client sends it 3 times. */
    @Test
    void closedPortIsRetried() throws Exception {
        String url = "http://count.tupl.test:" + Support.closedPort();
        TestResolver.refuse.set(0);
        TestResolver.lookups.set(0);
        int perSend;
        try (java.net.http.HttpClient h = java.net.http.HttpClient.newBuilder().version(java.net.http.HttpClient.Version.HTTP_1_1).build()) {
            h.send(java.net.http.HttpRequest.newBuilder(java.net.URI.create(url)).POST(java.net.http.HttpRequest.BodyPublishers.noBody()).build(),
                    java.net.http.HttpResponse.BodyHandlers.discarding());
        } catch (IOException e) {
            // refused, as meant
        }
        perSend = TestResolver.lookups.get();
        TestResolver.lookups.set(0);
        try (Client z = client(url)) {
            assertEquals(Code.UNAVAILABLE, fails(() -> z.grant(REL)).code());
        }
        assertEquals(3 * perSend, TestResolver.lookups.get(), "3 sends of " + perSend + " lookups each");
    }

    @Test
    void retryStopsAtDeadline() throws Exception {
        try (Fake f = new Fake((n, r) -> unavailable()); Client z = Client.builder(f.url).retryBackoff(Duration.ofSeconds(2)).build()) {
            // The first wait is uniform up to 2s, so about 1 call in 20 sleeps less than the 100ms and tries again with
            // almost no time left: then deadline_exceeded is as right as unavailable. What matters is the time, over
            // five calls, as a wait slept anyway shows on most but not all of them.
            for (int i = 0; i < 5; i++) {
                Instant start = Instant.now();
                Code c = fails(() -> z.withDeadline(Instant.now().plusMillis(100)).check(ALICE_EDITS)).code();
                assertTrue(c == Code.UNAVAILABLE || c == Code.DEADLINE_EXCEEDED, c.toString());
                assertTrue(Support.since(start).toMillis() < 300, "call " + i + ": " + Support.since(start));
            }
        }
    }

    @Test
    void timeoutHeader() throws Exception {
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{}"))) {
            Client.builder(f.url).timeout(Duration.ofMillis(200)).build().check(ALICE_EDITS);
            long ms = Long.parseLong(f.got.getFirst().header("Connect-Timeout-Ms"));
            assertTrue(ms > 0 && ms <= 200, "Connect-Timeout-Ms " + ms);
            client(f.url).check(ALICE_EDITS);
            long def = Long.parseLong(f.got.get(1).header("Connect-Timeout-Ms"));
            assertTrue(def > 9000 && def <= 10000, "default Connect-Timeout-Ms " + def);
        }
    }

    /** Connect-Timeout-Ms is what is left: of a deadline sooner than the timeout, and of the call on a retry. */
    @Test
    void timeoutHeaderIsWhatIsLeft() throws Exception {
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{}")); Client z = client(f.url)) {
            z.withDeadline(Instant.now().plusSeconds(2)).check(ALICE_EDITS);
            long ms = Long.parseLong(f.got.getFirst().header("Connect-Timeout-Ms"));
            assertTrue(ms > 1000 && ms <= 2000, "Connect-Timeout-Ms " + ms + " with 2s left");
        }
        try (Fake f = new Fake((n, r) -> n == 1 ? slowly(unavailable(), 300) : Reply.json(200, "{}"));
                Client z = Client.builder(f.url).timeout(Duration.ofSeconds(5)).retryBackoff(Duration.ofMillis(1)).build()) {
            z.check(ALICE_EDITS);
            long first = Long.parseLong(f.got.get(0).header("Connect-Timeout-Ms"));
            long second = Long.parseLong(f.got.get(1).header("Connect-Timeout-Ms"));
            assertTrue(first > 4500 && first <= 5000 && second > 0 && second <= 4700, "a retry 300ms in sent " + first + ", then " + second);
        }
    }

    static Reply slowly(Reply r, long ms) {
        try {
            Thread.sleep(ms);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
        return r;
    }

    /**
     * A backoff that isn't positive is refused; a huge one waits at most 2s, not overflows. 1L << 62 overflows only
     * when doubled, at the second wait; the first wait is at most 2s, so a 2.5s timeout always reaches it. An overflow
     * fails with another exception, not a code.
     */
    @Test
    void retryBackoffs() throws Exception {
        for (Duration d : List.of(Duration.ofMillis(-1), Duration.ZERO)) {
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> Client.builder("http://127.0.0.1:1").retryBackoff(d).build()).code(), d.toString());
        }
        try (Fake f = new Fake((n, r) -> unavailable())) {
            for (Duration d : List.of(Duration.ofNanos(1L << 62), Duration.ofDays(400L * 365), Duration.ofSeconds(Long.MAX_VALUE))) {
                Client z = Client.builder(f.url).timeout(Duration.ofMillis(2500)).retryBackoff(d).build();
                // A wait can leave too little time for the next try: then
                // deadline_exceeded is as right as unavailable.
                Code c = fails(() -> z.check(ALICE_EDITS)).code();
                assertTrue(c == Code.UNAVAILABLE || c == Code.DEADLINE_EXCEEDED, d + ": " + c);
            }
        }
    }

    /** A server that answers with the cursor it was sent would page forever: the read ends with internal, after the page's items. An empty page with a new cursor goes on. */
    @Test
    void aRepeatedCursorEndsTheRead() throws Exception {
        try (Fake f = new Fake((n, r) -> r.body().contains("\"cursor\":\"\"") ? Reply.json(200, "{\"nextCursor\":\"a\"}")
                        : r.body().contains("\"cursor\":\"a\"") ? Reply.json(200, "{\"resourceIds\":[\"x\"],\"nextCursor\":\"b\"}")
                        : Reply.json(200, "{\"resourceIds\":[\"y\"],\"nextCursor\":\"b\"}"));
                Client z = client(f.url)) {
            List<String> got = new java.util.ArrayList<>();
            TuplException e = fails(() -> z.lookup(user("alice").can("view").all("document")).limit(10).forEach(got::add));
            assertEquals(List.of("x", "y"), got);
            assertEquals(Code.INTERNAL, e.code());
            assertEquals(3, f.count());
        }
    }

    /** A key holding both ends of the range, 0x21 and 0x7E, is sent as it is. */
    @Test
    void aKeyAtTheEdgesIsSentAsItIs() throws Exception {
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{}")); Client z = Client.create(f.url, "tupl_!x~")) {
            z.check(ALICE_EDITS);
            assertEquals("Bearer tupl_!x~", f.got.getFirst().header("Authorization"));
        }
    }

    /** A trailing slash is trimmed, not doubled before the path. */
    @Test
    void trailingSlashIsTrimmed() throws Exception {
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{}")); Client z = client(f.url + "/")) {
            z.check(ALICE_EDITS);
            assertEquals("/tupl.v1.PermissionsService/Check", f.got.getFirst().path());
        }
    }

    @Test
    void expiredDeadlineIsntSent() throws Exception {
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{}")); Client z = client(f.url)) {
            assertEquals(Code.DEADLINE_EXCEEDED, fails(() -> z.withDeadline(Instant.now()).check(ALICE_EDITS)).code());
            assertEquals(0, f.count());
        }
    }

    @Test
    void userAgent() throws Exception {
        // Maven passes the pom's version, which the client must report.
        String pom = System.getProperty("tupl.pomVersion");
        assertNotNull(pom, "run by Maven, which sets tupl.pomVersion");
        assertEquals(pom, Client.VERSION);
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{}")); Client z = client(f.url)) {
            z.check(ALICE_EDITS);
            assertEquals("tupl-java/" + pom, f.got.getFirst().header("User-Agent"));
        }
    }

    @Test
    void errorFields() throws Exception {
        try (Fake f = new Fake((n, r) -> Reply.json(400, "{\"code\":\"failed_precondition\",\"message\":\"no schema\"}")
                        .with("Tupl-Error-Reason", "no_schema").with("Tupl-Request-Id", "R1"));
                Client z = client(f.url)) {
            TuplException e = fails(() -> z.check(ALICE_EDITS));
            assertEquals(List.of(Code.FAILED_PRECONDITION, "no_schema", "R1"), List.of(e.code(), e.reason(), e.requestId()));
            assertTrue(e.getMessage().contains("R1"), e.getMessage());
            assertTrue(e.getMessage().contains("no schema"), "the server's message is dropped: " + e.getMessage());
            assertEquals("failed_precondition", e.code().toString());
        }
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{\"results\":[{\"error\":{\"code\":\"invalid_argument\",\"message\":\"bad\",\"reason\":\"invalid\"}}]}"));
                Client z = client(f.url)) {
            TuplException e = fails(() -> z.checkAll(List.of(ALICE_EDITS)));
            assertEquals(List.of(Code.INVALID_ARGUMENT, "invalid"), List.of(e.code(), e.reason()));
        }
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"}]}")); Client z = client(f.url)) {
            assertEquals(Code.INTERNAL, fails(() -> z.checkAll(List.of(ALICE_EDITS, ALICE_EDITS))).code());
        }
    }

    /** The replies every SDK must deny (sdk/conformance/deny.json): a check returns false or fails, and is never allowed. */
    @Test
    void sharedDenials() throws Exception {
        JsonNode table = Support.JSON.readTree(Support.root().resolve("sdk/conformance/deny.json").toFile());
        assertTrue(table.get("replies").size() >= 10);
        for (JsonNode row : table.get("replies")) {
            String body = row.get("body").stringValue();
            try (Fake f = new Fake((n, r) -> Reply.json(200, body)); Client z = client(f.url)) {
                boolean allowed;
                try {
                    allowed = z.check(ALICE_EDITS);
                } catch (TuplException e) {
                    allowed = false;
                }
                assertFalse(allowed, row.get("name").stringValue());
                Result decided;
                try {
                    decided = z.decide(ALICE_EDITS).result();
                } catch (TuplException e) {
                    decided = Result.DENIED;
                }
                assertNotEquals(Result.ALLOWED, decided, "decide with " + row.get("name").stringValue());
            }
        }
    }

    /** The replies every SDK must read the same way (sdk/conformance/http-errors.json). */
    @Test
    void httpErrors() throws Exception {
        JsonNode table = Support.JSON.readTree(Support.root().resolve("sdk/conformance/http-errors.json").toFile());
        assertFalse(table.get("replies").isEmpty());
        for (JsonNode row : table.get("replies")) {
            Map<String, String> headers = new java.util.HashMap<>();
            row.get("headers").properties().forEach(e -> headers.put(e.getKey(), e.getValue().stringValue()));
            Reply reply = new Reply(row.get("status").intValue(), headers, row.get("body").stringValue());
            for (Call c : List.of(WRITES.getFirst(), READS.getFirst())) {
                int sends = row.get(c == READS.getFirst() ? "read_sends" : "write_sends").intValue();
                try (Fake f = new Fake((n, r) -> reply); Client z = client(f.url)) {
                    TuplException e = fails(() -> c.run().accept(z));
                    assertEquals(List.of(row.get("code").stringValue(), row.get("reason").stringValue(), sends),
                            List.of(e.code().toString(), e.reason(), f.count()), row.get("name").stringValue() + ", " + c.name() + ": " + e.getMessage());
                }
            }
        }
    }

    static void sleep(long ms) {
        try {
            Thread.sleep(ms);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    static void write(Socket s, String text) throws IOException {
        OutputStream o = s.getOutputStream();
        o.write(text.getBytes(StandardCharsets.UTF_8));
        o.flush();
    }

    /** A write that reached the server isn't retried; a read is. The JDK sends a POST once on a hang-up. */
    @Test
    void realSockets() throws Exception {
        Support.RawAnswer hangUp = s -> {};
        Support.RawAnswer cutOff = s -> write(s, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"writ");
        for (var answer : List.of(Map.entry("hangs up", hangUp), Map.entry("cuts the reply off", cutOff))) {
            for (var c : List.of(Map.entry(WRITES.getFirst(), 1), Map.entry(READS.getFirst(), 3))) {
                try (Raw r = new Raw(answer.getValue()); Client z = client(r.url)) {
                    TuplException e = fails(() -> c.getKey().run().accept(z));
                    assertEquals(List.of(Code.UNAVAILABLE, c.getValue()), List.of(e.code(), r.requests.get()),
                            "a server that " + answer.getKey() + ", " + c.getKey().name() + ": " + e.getMessage());
                }
            }
        }
    }

    /** The timeout bounds the whole call, not each read: a reply that keeps coming, a byte at a time, still ends at the deadline. */
    @Test
    void deadlineHoldsAgainstASlowReply() throws Exception {
        String body = "{\"result\": \"RESULT_HAS_PERMISSION\"" + " ".repeat(25) + "}";
        for (String[] drip : new String[][] {
                {"the body", "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: " + body.length() + "\r\n\r\n", body},
                {"the headers", "HTTP/1.1 200 OK\r\n", "Content-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"}}) {
            try (Raw r = new Raw(s -> {
                        write(s, drip[1]);
                        for (char ch : drip[2].toCharArray()) {
                            sleep(200);
                            write(s, String.valueOf(ch));
                        }
                    });
                    Client z = Client.builder(r.url).timeout(Duration.ofMillis(500)).build()) {
                Instant start = Instant.now();
                TuplException e = fails(() -> z.check(ALICE_EDITS));
                Duration took = Support.since(start);
                assertEquals(Code.DEADLINE_EXCEEDED, e.code(), "a reply that drips " + drip[0] + ": " + e.getMessage());
                assertTrue(took.toMillis() < 800, "a reply that drips " + drip[0] + ": took " + took);
            }
        }
    }

    /**
     * When the deadline passes mid-reply, the client cancels the exchange: the server sees the connection close soon
     * after, rather than the JDK reading the slow reply to its end.
     */
    @Test
    void theExchangeIsCancelledAtTheDeadline() throws Exception {
        java.util.concurrent.atomic.AtomicReference<Instant> closed = new java.util.concurrent.atomic.AtomicReference<>();
        try (Raw r = new Raw(s -> {
                    write(s, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n");
                    try {
                        for (int i = 0; i < 100; i++) {
                            sleep(100);
                            write(s, " ");
                        }
                    } catch (IOException e) {
                        closed.set(Instant.now());
                    }
                });
                Client z = Client.builder(r.url).timeout(Duration.ofMillis(500)).build()) {
            assertEquals(Code.DEADLINE_EXCEEDED, fails(() -> z.check(ALICE_EDITS)).code());
            Instant gaveUp = Instant.now();
            for (int i = 0; i < 30 && closed.get() == null; i++) {
                sleep(100);
            }
            assertNotNull(closed.get(), "the server could still write 3s after the deadline: the exchange wasn't cancelled");
            assertTrue(Duration.between(gaveUp, closed.get()).toMillis() < 1500, "closed " + Duration.between(gaveUp, closed.get()) + " after the deadline");
        }
    }

    /** A lookup slower than the timeout: the call ends at the deadline, and the request isn't sent later. */
    @Test
    void nothingIsSentAfterTheDeadline() throws Exception {
        try (Raw r = new Raw(s -> write(s, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"));
                Client z = Client.builder("http://slow.tupl.test:" + r.port()).timeout(Duration.ofMillis(500)).build()) {
            Instant start = Instant.now();
            assertEquals(Code.DEADLINE_EXCEEDED, fails(() -> z.revoke(REL)).code());
            assertTrue(Support.since(start).toMillis() < 800);
            sleep(1000);
            assertEquals(0, r.requests.get(), "the revoke was sent after its deadline");
        }
    }

    /** A paged read ends after an error, so a loop that logs errors and goes on doesn't send the same page forever. */
    @Test
    void pagesEndAfterAnError() throws Exception {
        try (Fake f = new Fake((n, r) -> Reply.json(403, "{\"code\":\"permission_denied\",\"message\":\"no\"}")); Client z = client(f.url)) {
            Iterator<Relationship> it = z.read(match("document", "", "")).iterator();
            assertEquals(Code.PERMISSION_DENIED, fails(it::hasNext).code());
            assertFalse(it.hasNext());
            assertEquals(1, f.count());
        }
    }

    /** A bad URL is the caller's mistake: invalid_argument when the client is built, never a retried unavailable. */
    @Test
    void badUrlsAreRefused() {
        for (String url : new String[] {"localhost:8080", "not a url", "ftp://x", "", "http://", "http://127.0.0.1:1?x=1", "http://127.0.0.1:1#a", "http://127.0.0.1:1/p?", "http:/x", "http:x",
                "http://zuser:zpass-123@127.0.0.1:1", "http://zuser@127.0.0.1:1", "http://@127.0.0.1:1", "HTTPS://zuser:zpass-123@127.0.0.1:1/p?x"}) {
            TuplException e = fails(() -> Client.create(url, KEY));
            assertEquals(List.of(Code.INVALID_ARGUMENT, "invalid"), List.of(e.code(), e.reason()), url);
            // A user or password in the URL is shown nowhere.
            StringWriter trace = new StringWriter();
            e.printStackTrace(new PrintWriter(trace));
            for (String p : List.of(e.toString(), e.getMessage(), trace.toString())) {
                assertFalse(p.contains("zuser") || p.contains("zpass"), url + ": the credentials are printed: " + p);
            }
        }
        assertEquals(Code.INVALID_ARGUMENT, fails(() -> Client.create(null, KEY)).code());
    }

    /** Nulls, which a type can't rule out, are invalid_argument before anything is sent. */
    @Test
    void nullsAreRefused() throws Exception {
        try (Fake f = new Fake((n, r) -> ok()); Client z = client(f.url)) {
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> z.check(null)).code());
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> z.write(touch(REL), null)).code());
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> user(null)).code());
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> z.using(null)).code());
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> z.grant((Relationship) null)).code());
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> z.grant((Relationship[]) null)).code());
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> z.write((WriteOp[]) null)).code());
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> z.write(touch(REL, null))).code());
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> z.write(new Touch(java.util.Arrays.asList(REL, null)))).code());
            assertEquals(0, f.count());
        }
    }

    /** Schemes are case-insensitive, and a path prefix is fine. */
    @Test
    void urlForms() {
        // An @ in the path isn't a user.
        for (String url : new String[] {"HTTP://127.0.0.1:1", "http://127.0.0.1:1/prefix/", "http://127.0.0.1:1/at@path"}) {
            Client.create(url, null).close();
        }
    }

    /** A key with a control character, as a key read from a file may end in a newline, is refused, and nothing shows any part of it. */
    @Test
    void badKeysAreRefused() {
        for (String key : new String[] {"sekrit\nkey-456", "sekrit\rkey-456", "sekrit\0key-456", "sekritkey-456\n", "sekrit\tkey-456", "sekrit key-456", "sekrit€key-456", "sekritékey-456", "sekrit\u007fkey-456"}) {
            TuplException e = fails(() -> Client.create("http://tupl.test", key));
            assertEquals(List.of(Code.INVALID_ARGUMENT, "invalid"), List.of(e.code(), e.reason()));
            StringWriter trace = new StringWriter();
            e.printStackTrace(new PrintWriter(trace));
            for (String p : List.of(e.toString(), e.getMessage(), trace.toString())) {
                assertFalse(p.contains("sekrit") || p.contains("key-456"), "part of the key is printed: " + p);
            }
        }
    }

    /** A far-off deadline or a timeout of centuries saturates instead of overflowing; the timeout still holds. */
    @Test
    void farDeadlinesSaturate() throws Exception {
        try (Fake f = new Fake((n, r) -> ok())) {
            assertTrue(client(f.url).withDeadline(Instant.MAX).check(ALICE_EDITS));
            long ms = Long.parseLong(f.got.getFirst().header("Connect-Timeout-Ms"));
            assertTrue(ms > 9000 && ms <= 10000, "withDeadline(Instant.MAX) lost the 10s timeout: Connect-Timeout-Ms " + ms);
            assertTrue(Client.builder(f.url).timeout(Duration.ofDays(400L * 365)).build().check(ALICE_EDITS));
            // Past 10 digits of ms, as connect-go does, no header: a server refuses a longer one.
            assertNull(f.got.get(1).header("Connect-Timeout-Ms"), "400 years sent Connect-Timeout-Ms");
            assertTrue(Client.builder(f.url).timeout(Duration.ofDays(200)).build().check(ALICE_EDITS));
            assertNull(f.got.get(2).header("Connect-Timeout-Ms"), "200 days sent Connect-Timeout-Ms");
        }
    }

    static Instant micros(long us) {
        return Instant.EPOCH.plusNanos(us * 1000);
    }

    /** REL as a reply carries it, with this expiresAt (JSON), or none for null. */
    static String relJson(String expiresAt) {
        return "{\"resource\":{\"type\":\"document\",\"id\":\"x\"},\"relation\":\"owner\",\"subject\":{\"type\":\"user\",\"id\":\"a\"}"
                + (expiresAt == null ? "" : ",\"expiresAt\":" + expiresAt) + "}";
    }

    /** A fake server that answers reads with rels, and a schema write with rels as an orphan sample. */
    static Fake serving(List<String> rels) throws IOException {
        String list = "[" + String.join(",", rels) + "]";
        return new Fake((n, r) -> Reply.json(200, r.path().endsWith("/WriteSchema")
                ? "{\"orphans\":[{\"reason\":\"r\",\"count\":" + rels.size() + ",\"sample\":" + list + "}]}"
                : "{\"relationships\":" + list + "}"));
    }

    /** An expiration goes out as RFC 3339 in UTC, with no trailing zeros, and only on the relationships that have one. */
    @Test
    void expirationsAreSentOnlyWhenSet() throws Exception {
        try (Fake f = new Fake((n, r) -> ok()); Client z = client(f.url)) {
            z.grant(REL, REL.until(micros(4_115_536_200_000_000L)));
            z.write(create(REL.until(micros(4_136_846_706_700_000L)), REL), touch(REL.until(micros(4_102_444_800_123_456L))));
            List<String> sent = new ArrayList<>();
            for (Support.Got g : f.got) {
                for (JsonNode u : Support.JSON.readTree(g.body()).get("updates")) {
                    JsonNode at = u.get("relationship").get("expiresAt");
                    sent.add(u.get("op").stringValue() + " " + (at == null ? "unset" : at.toString()));
                }
            }
            assertEquals(List.of("OP_TOUCH unset", "OP_TOUCH \"2100-06-01T12:30:00Z\"", "OP_CREATE \"2101-02-03T04:05:06.7Z\"",
                    "OP_CREATE unset", "OP_TOUCH \"2100-01-01T00:00:00.123456Z\""), sent);
        }
    }

    /** A time the server can't keep exactly is refused before anything is sent, never rounded: nanoseconds, at or before 1970, past the year 9999. */
    @Test
    void expirationsTheServerCantKeepAreRefused() throws Exception {
        try (Fake f = new Fake((n, r) -> ok()); Client z = client(f.url)) {
            for (Instant t : List.of(micros(4_102_444_800_123_456L).plusNanos(1), Instant.EPOCH, Instant.EPOCH.minusSeconds(1),
                    Instant.parse("+10000-01-01T00:00:00Z"))) {
                for (Runnable call : List.<Runnable>of(() -> z.grant(REL.until(t)), () -> z.write(touch(REL), create(REL.until(t))))) {
                    TuplException e = fails(call);
                    assertEquals(List.of(Code.INVALID_ARGUMENT, "invalid"), List.of(e.code(), e.reason()), t.toString());
                }
            }
            assertEquals(Code.INVALID_ARGUMENT, fails(() -> REL.until(null)).code());
            assertEquals(0, f.count());
        }
    }

    /**
     * A reply's expiresAt reads to the exact microsecond, in the forms RFC 3339 allows: an offset, and fractions with
     * zeros past the microseconds. One that is missing or null is none.
     */
    @Test
    void expirationsAreReadToTheMicrosecond() throws Exception {
        Map<String, Long> forms = new java.util.LinkedHashMap<>();
        forms.put("2100-01-01T00:00:00.123456Z", 4_102_444_800_123_456L);
        forms.put("2100-01-01T00:00:00.123456000Z", 4_102_444_800_123_456L);
        forms.put("2100-01-01T01:00:00.123456+01:00", 4_102_444_800_123_456L);
        forms.put("2099-12-31T23:00:00.123456-01:00", 4_102_444_800_123_456L);
        forms.put("2101-02-03T04:05:06.700Z", 4_136_846_706_700_000L);
        forms.put("2100-06-01T12:30:00Z", 4_115_536_200_000_000L);
        List<String> rels = new ArrayList<>();
        List<Instant> want = new ArrayList<>();
        forms.forEach((s, us) -> {
            rels.add(relJson("\"" + s + "\""));
            want.add(micros(us));
        });
        rels.add(relJson(null));
        rels.add(relJson("null"));
        want.add(null);
        want.add(null);
        try (Fake f = serving(rels); Client z = client(f.url)) {
            List<Relationship> read = z.read(match("document", "", "")).toList();
            assertEquals(want, read.stream().map(Relationship::expiresAt).toList(), "read");
            List<Relationship> sample = z.writeSchema("definition user {}", SchemaOptions.NONE).orphans().getFirst().sample();
            assertEquals(want, sample.stream().map(Relationship::expiresAt).toList(), "orphan sample");
            assertEquals("document:x#owner@user:a[expiration:2100-01-01T00:00:00.123456Z]", read.getFirst().toString());
            assertEquals("document:x#owner@user:a[expiration:2101-02-03T04:05:06.7Z]", read.get(4).toString());
            assertEquals("document:x#owner@user:a", read.getLast().toString());
        }
    }

    /** An expiresAt that isn't an RFC 3339 time the server could have kept is an error, never a relationship that silently doesn't expire. */
    @Test
    void malformedExpirationsAreErrors() throws Exception {
        for (String bad : List.of("\"soon\"", "4102444800", "{\"seconds\":4102444800}", "true", "\"\"", "\"2100-01-01T00:00:00.123456789Z\"",
                "\"2100-01-01T00:00:60Z\"", "\"2101-02-30T00:00:00Z\"", "\"2100-02-29T00:00:00Z\"", "\"1970-01-01T00:00:00Z\"",
                "\"2100-01-01 00:00:00Z\"", "\"2100-01-01T00:00:00\"", "\"2100-01-01t00:00:00Z\"", "\"2100-01-01T00:00:00+24:00\"",
                "\"9999-12-31T23:59:59-01:00\"", "\"2100-01-01T00:00:00.12345١Z\"")) {
            try (Fake f = serving(List.of(relJson(null), relJson(bad))); Client z = client(f.url)) {
                assertEquals(Code.INTERNAL, fails(() -> z.read(match("document", "", "")).toList()).code(), "read " + bad);
                assertEquals(Code.INTERNAL, fails(() -> z.writeSchema("definition user {}", SchemaOptions.NONE)).code(), "schema " + bad);
            }
        }
    }

    /** A context with its keys out of order at two levels, and a null, a list and a boolean among its values. */
    static Map<String, Object> unsorted() {
        Map<String, Object> inner = new LinkedHashMap<>();
        inner.put("z", true);
        inner.put("b", null);
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("user_ip", "10.1.2.3");
        m.put("cidrs", List.of("10.0.0.0/8", "192.168.0.0/16"));
        m.put("a", inner);
        return m;
    }

    /** unsorted() as compact JSON, its keys sorted. */
    static final String SORTED = "{\"a\":{\"b\":null,\"z\":true},\"cidrs\":[\"10.0.0.0/8\",\"192.168.0.0/16\"],\"user_ip\":\"10.1.2.3\"}";

    /** REL as a reply carries it, with these fields after its subject. */
    static String relWith(String fields) {
        return "{\"resource\":{\"type\":\"document\",\"id\":\"x\"},\"relation\":\"owner\",\"subject\":{\"type\":\"user\",\"id\":\"a\"}" + fields + "}";
    }

    /**
     * A caveat goes out as its name, with its context, keys sorted, only when the context sets something; a
     * relationship without one sends no caveat. Dropped, a relation that lists both forms would grant without the
     * condition.
     */
    @Test
    void caveatsAreSentOnlyWhenSet() throws Exception {
        try (Fake f = new Fake((n, r) -> ok()); Client z = client(f.url)) {
            z.grant(REL, REL.caveated("on_net"), REL.caveated("on_net", unsorted()));
            z.write(create(REL.caveated("on_net", Map.of()).until(micros(4_102_444_800_000_000L))),
                    touch(REL.until(micros(4_102_444_800_000_000L)).caveated("on_net", Map.of("cidr", "10.0.0.0/8"))));
            List<String> sent = new ArrayList<>();
            for (Support.Got g : f.got) {
                for (JsonNode u : Support.JSON.readTree(g.body()).get("updates")) {
                    sent.add(u.get("op").stringValue() + " " + u.get("relationship"));
                }
            }
            String rel = relWith("");
            rel = rel.substring(0, rel.length() - 1);
            assertEquals(List.of(
                    "OP_TOUCH " + rel + "}",
                    "OP_TOUCH " + rel + ",\"caveat\":{\"name\":\"on_net\"}}",
                    "OP_TOUCH " + rel + ",\"caveat\":{\"name\":\"on_net\",\"context\":" + SORTED + "}}",
                    "OP_CREATE " + rel + ",\"expiresAt\":\"2100-01-01T00:00:00Z\",\"caveat\":{\"name\":\"on_net\"}}",
                    "OP_TOUCH " + rel + ",\"expiresAt\":\"2100-01-01T00:00:00Z\",\"caveat\":{\"name\":\"on_net\",\"context\":{\"cidr\":\"10.0.0.0/8\"}}}"), sent);
        }
    }

    static String sentContext(JsonNode b) {
        return b.has("context") ? b.get("context").toString() : "unset";
    }

    /**
     * A context goes out on a check, a decide, an explain, each item of a bulk check and both lookups, keys sorted, only
     * when it sets something. with and comparedWith keep each other's part, and change nothing they are called on.
     */
    @Test
    void contextsAreSentOnlyWhenSet() throws Exception {
        try (Fake f = new Fake((n, r) -> Reply.json(200, r.path().endsWith("/BulkCheck") ? "{\"results\":[{},{},{}]}" : "{}")); Client z = client(f.url)) {
            Map<String, Object> ip = Map.of("user_ip", "10.1.2.3");
            z.check(ALICE_EDITS.with(unsorted()));
            z.decide(ALICE_EDITS.with(ip));
            z.explain(ALICE_EDITS.with(unsorted()));
            z.check(ALICE_EDITS.with(Map.of()));
            z.decide(ALICE_EDITS);
            z.checkAll(List.of(ALICE_EDITS.with(unsorted()), ALICE_EDITS, ALICE_EDITS.with(ip).comparedWith(true)));
            LookupRequest l = user("alice").can("view").all("document");
            z.lookup(l.with(unsorted())).toList();
            z.lookup(l).toList();
            SubjectsRequest s = subjects("user").can("view").on("document", "readme");
            z.lookupSubjects(s.with(unsorted())).toList();
            z.lookupSubjects(s.with(Map.of())).toList();
            List<String> sent = new ArrayList<>();
            for (Support.Got g : f.got) {
                JsonNode b = Support.JSON.readTree(g.body());
                String method = g.path().substring(g.path().lastIndexOf('/') + 1);
                if (method.equals("BulkCheck")) {
                    b.get("items").forEach(it -> sent.add(method + " " + sentContext(it) + " " + legacy(it)));
                } else {
                    sent.add(method + " " + sentContext(b));
                }
            }
            assertEquals(List.of("Check " + SORTED, "Check {\"user_ip\":\"10.1.2.3\"}", "Check " + SORTED, "Check unset", "Check unset",
                    "BulkCheck " + SORTED + " unset", "BulkCheck unset unset", "BulkCheck {\"user_ip\":\"10.1.2.3\"} true",
                    "LookupResources " + SORTED, "LookupResources unset", "LookupSubjects " + SORTED, "LookupSubjects unset"), sent);
            assertEquals(Boolean.FALSE, ALICE_EDITS.comparedWith(false).with(ip).legacyAllowed(), "with dropped the legacy decision");
            assertEquals(Map.of(), ALICE_EDITS.context(), "with changed the check it was called on");
            assertEquals(Map.of(), l.context(), "with changed the lookup it was called on");
        }
    }

    /**
     * A context is kept as JSON makes it, its keys sorted at every level, unmodifiable, and a copy: changing the map it
     * was made from changes nothing.
     */
    @Test
    void contextsAreKeptSortedAndUnmodifiable() {
        Map<String, Object> m = unsorted();
        m.put("ips", new String[] {"10.1.2.3", "10.1.2.4"});
        CheckRequest c = ALICE_EDITS.with(m);
        m.put("late", "x");
        assertEquals(List.of("a", "cidrs", "ips", "user_ip"), List.copyOf(c.context().keySet()));
        assertEquals(List.of("b", "z"), List.copyOf(((Map<?, ?>) c.context().get("a")).keySet()));
        assertEquals(List.of("10.1.2.3", "10.1.2.4"), c.context().get("ips"));
        assertThrows(UnsupportedOperationException.class, () -> c.context().put("x", "y"));
        assertThrows(UnsupportedOperationException.class, () -> REL.caveated("on_net", unsorted()).caveat().context().clear());
        assertEquals(new Caveat("on_net", unsorted()), REL.caveated("on_net", unsorted()).caveat());
    }

    /** A value Jackson can't write: its accessor throws. */
    record Unwritable(String value) {
        @Override
        public String value() {
            throw new IllegalStateException("unwritable");
        }
    }

    /** A context JSON can't hold, a null one, and a caveat without a name are invalid_argument, before anything is sent. */
    @Test
    void badCaveatsAndContextsAreRefused() {
        Map<String, Object> nullKey = new java.util.HashMap<>();
        nullKey.put(null, "x");
        LookupRequest l = user("alice").can("view").all("document");
        SubjectsRequest s = subjects("user").can("view").on("document", "readme");
        for (Map<String, Object> bad : List.of(nullKey, Map.<String, Object>of("user_ip", new Unwritable("10.1.2.3")))) {
            for (Runnable call : List.<Runnable>of(() -> ALICE_EDITS.with(bad), () -> l.with(bad), () -> s.with(bad), () -> REL.caveated("on_net", bad),
                    () -> new Caveat("on_net", bad))) {
                assertEquals(List.of(Code.INVALID_ARGUMENT, "invalid"), List.of(fails(call).code(), fails(call).reason()), bad.toString());
            }
        }
        for (Runnable call : List.<Runnable>of(() -> ALICE_EDITS.with(null), () -> l.with(null), () -> s.with(null), () -> REL.caveated(null),
                () -> REL.caveated(null, Map.of()), () -> REL.caveated("on_net", null), () -> REL.caveated(""), () -> new Caveat("", Map.of("a", "b")))) {
            assertEquals(Code.INVALID_ARGUMENT, fails(call).code());
        }
    }

    /**
     * A reply's caveat reads back with its context, keys sorted, in reads and orphan samples, and prints before the
     * expiration. A missing or null caveat is none; a missing, null or empty context is none.
     */
    @Test
    void caveatsAreReadBack() throws Exception {
        String unsortedJson = "{\"user_ip\":\"10.1.2.3\",\"cidrs\":[\"10.0.0.0/8\",\"192.168.0.0/16\"],\"a\":{\"z\":true,\"b\":null}}";
        List<String> rels = List.of(
                relWith(",\"caveat\":{\"name\":\"on_net\",\"context\":" + unsortedJson + "}"),
                relWith(",\"caveat\":{\"name\":\"on_net\"}"),
                relWith(",\"caveat\":{\"name\":\"on_net\",\"context\":null}"),
                relWith(",\"caveat\":{\"name\":\"on_net\",\"context\":{}}"),
                relWith(",\"caveat\":{\"context\":{\"cidr\":\"10.0.0.0/8\"},\"name\":\"on_net\"},\"expiresAt\":\"2100-01-01T00:00:00Z\""),
                relWith(",\"caveat\":null"),
                relWith(""));
        String base = "document:x#owner@user:a";
        List<String> want = List.of(base + "[on_net:" + SORTED + "]", base + "[on_net]", base + "[on_net]", base + "[on_net]",
                base + "[on_net:{\"cidr\":\"10.0.0.0/8\"}][expiration:2100-01-01T00:00:00Z]", base, base);
        try (Fake f = serving(rels); Client z = client(f.url)) {
            List<Relationship> read = z.read(match("document", "", "")).toList();
            assertEquals(want, read.stream().map(Relationship::toString).toList(), "read");
            assertEquals(REL.caveated("on_net", unsorted()), read.getFirst());
            assertEquals(new Caveat("on_net", Map.of()), read.get(1).caveat());
            assertEquals(REL.caveated("on_net", Map.of("cidr", "10.0.0.0/8")).until(micros(4_102_444_800_000_000L)), read.get(4));
            assertNull(read.get(5).caveat());
            assertNull(read.getLast().caveat());
            List<Relationship> sample = z.writeSchema("definition user {}", SchemaOptions.NONE).orphans().getFirst().sample();
            assertEquals(want, sample.stream().map(Relationship::toString).toList(), "orphan sample");
        }
    }

    /** A caveat that isn't a name and an object for a context is an error, never a relationship that silently has no condition. */
    @Test
    void malformedCaveatsAreErrors() throws Exception {
        for (String bad : List.of("\"on_net\"", "true", "[]", "{}", "{\"name\":\"\"}", "{\"name\":5}", "{\"name\":null}", "{\"context\":{\"a\":\"b\"}}",
                "{\"name\":\"on_net\",\"context\":\"{}\"}", "{\"name\":\"on_net\",\"context\":[]}", "{\"name\":\"on_net\",\"context\":1}")) {
            try (Fake f = serving(List.of(relWith(""), relWith(",\"caveat\":" + bad))); Client z = client(f.url)) {
                assertEquals(Code.INTERNAL, fails(() -> z.read(match("document", "", "")).toList()).code(), "read " + bad);
                assertEquals(Code.INTERNAL, fails(() -> z.writeSchema("definition user {}", SchemaOptions.NONE)).code(), "schema " + bad);
            }
        }
    }

    /** Each node of an explanation as "kind relation conditional", depth first. */
    static void walk(Explanation e, List<String> out) {
        out.add(e.kind() + " " + e.relation() + " " + e.conditional());
        e.children().forEach(c -> walk(c, out));
    }

    /**
     * An explanation's conditional reads on every node, nested ones included; missing is false. The constructor
     * without it makes a node that isn't conditional.
     */
    @Test
    void explanationsMarkWhatIsConditional() throws Exception {
        String tree = "{\"kind\":\"permission\",\"relation\":\"view\",\"conditional\":true,\"children\":["
                + "{\"kind\":\"relation\",\"relation\":\"owner\"},"
                + "{\"kind\":\"relation\",\"relation\":\"viewer\",\"conditional\":true,\"children\":["
                + "{\"kind\":\"relationship\",\"relation\":\"viewer\",\"conditional\":true,\"note\":\"missing user_ip\"},"
                + "{\"kind\":\"relationship\",\"relation\":\"viewer\",\"conditional\":false}]}]}";
        try (Fake f = new Fake((n, r) -> Reply.json(200, "{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[\"user_ip\"],\"explanation\":" + tree + "}"));
                Client z = client(f.url)) {
            Explained e = z.explain(ALICE_EDITS);
            assertFalse(e.allowed());
            List<String> nodes = new ArrayList<>();
            walk(e.explanation(), nodes);
            assertEquals(List.of("permission view true", "relation owner false", "relation viewer true", "relationship viewer true",
                    "relationship viewer false"), nodes);
        }
        assertFalse(new Explanation("nil", false, null, "", "", "", "", List.of(), 0).conditional());
    }

    /**
     * decide tells allowed, denied and conditional apart, with the parameters a conditional answer lacks, none when the
     * reply names none. check, explain and checkAll count a conditional answer as not allowed. Only RESULT_CONDITIONAL
     * by name is conditional, and missingContext counts only there.
     */
    @Test
    void conditionalAnswers() throws Exception {
        Map<String, Decision> replies = new LinkedHashMap<>();
        replies.put("{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[\"cidr\",\"user_ip\"]}", new Decision(Result.CONDITIONAL, List.of("cidr", "user_ip")));
        replies.put("{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[\"user_ip\"],\"allowed\":true}", new Decision(Result.CONDITIONAL, List.of("user_ip")));
        replies.put("{\"result\":\"RESULT_CONDITIONAL\"}", new Decision(Result.CONDITIONAL, List.of()));
        replies.put("{\"result\":\"RESULT_HAS_PERMISSION\",\"missingContext\":[\"user_ip\"]}", new Decision(Result.ALLOWED, List.of()));
        replies.put("{\"result\":\"RESULT_NO_PERMISSION\",\"missingContext\":[\"user_ip\"]}", new Decision(Result.DENIED, List.of()));
        replies.put("{\"result\":3,\"missingContext\":[\"user_ip\"]}", new Decision(Result.DENIED, List.of()));
        replies.put("{\"result\":\"RESULT_UNSPECIFIED\"}", new Decision(Result.DENIED, List.of()));
        replies.put("{\"missingContext\":[\"user_ip\"]}", new Decision(Result.DENIED, List.of()));
        replies.forEach((body, want) -> {
            boolean allowed = want.result() == Result.ALLOWED;
            try (Fake f = new Fake((n, r) -> Reply.json(200, r.path().endsWith("/BulkCheck") ? "{\"results\":[" + body + "," + body + "]}" : body));
                    Client z = client(f.url)) {
                assertEquals(want, z.decide(ALICE_EDITS), "decide with " + body);
                assertEquals(allowed, z.check(ALICE_EDITS), "check with " + body);
                assertEquals(allowed, z.explain(ALICE_EDITS).allowed(), "explain with " + body);
                assertEquals(List.of(allowed, allowed), z.checkAll(List.of(ALICE_EDITS, ALICE_EDITS)), "checkAll with " + body);
            } catch (IOException e) {
                throw new java.io.UncheckedIOException(e);
            }
        });
    }
}
