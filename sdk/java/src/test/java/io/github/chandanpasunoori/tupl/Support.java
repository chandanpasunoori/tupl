package io.github.chandanpasunoori.tupl;

import com.sun.net.httpserver.HttpServer;
import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import tools.jackson.databind.JsonNode;
import tools.jackson.databind.json.JsonMapper;

/** What the tests share: the conformance test server, and fake and raw servers. */
final class Support {
    private Support() {}

    static final JsonMapper JSON = JsonMapper.builder().build();

    static Path root() {
        return Path.of(System.getProperty("user.dir")).resolve("../..").normalize();
    }

    private static String helper;

    /** The conformance test server: $TUPL_TESTSERVER as make sets it, or else built here with go, so the tests never skip. */
    static synchronized String helper() throws IOException, InterruptedException {
        if (helper != null) {
            return helper;
        }
        String env = System.getenv("TUPL_TESTSERVER");
        if (env != null && !env.isEmpty()) {
            return helper = env;
        }
        Path dir = Files.createTempDirectory("tupl-java-test-");
        for (String[] b : new String[][] {{"tupl", "./cmd/tupl"}, {"tupl-testserver", "./sdk/conformance/testserver"}}) {
            Process p = new ProcessBuilder("go", "build", "-o", dir.resolve(b[0]).toString(), b[1]).directory(root().toFile()).inheritIO().start();
            if (p.waitFor() != 0) {
                throw new IOException("go build " + b[1] + " failed");
            }
        }
        return helper = dir.resolve("tupl-testserver").toString();
    }

    /** A running test server. close() stops it, and checks it stopped cleanly. */
    static final class Server implements AutoCloseable {
        final String url;
        // The admin listener, which serves /metrics.
        final String admin;
        final Map<String, String> keys;
        private final Process p;

        Server(String url, String admin, Map<String, String> keys, Process p) {
            this.url = url;
            this.admin = admin;
            this.keys = keys;
            this.p = p;
        }

        // Closing stdin is the helper's signal to stop its server; a kill is
        // the last resort. (Even then the server stops: it watches a pipe the
        // helper holds.)
        @Override
        public void close() throws IOException {
            p.getOutputStream().close();
            boolean stopped;
            try {
                stopped = p.waitFor(10, TimeUnit.SECONDS);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                throw new IOException(e);
            }
            if (!stopped) {
                p.destroyForcibly();
                throw new AssertionError("the test server didn't stop when its stdin closed");
            }
            if (p.exitValue() != 0) {
                throw new AssertionError("the test server exited with " + p.exitValue());
            }
        }
    }

    static Server start(Map<String, Integer> flags) throws Exception {
        List<String> args = new ArrayList<>(List.of(helper(), "--"));
        new TreeMap<>(flags).forEach((k, v) -> args.add("--" + k + "=" + v));
        Process p = new ProcessBuilder(args).redirectError(ProcessBuilder.Redirect.INHERIT).start();
        String line = new BufferedReader(new InputStreamReader(p.getInputStream(), StandardCharsets.UTF_8)).readLine();
        if (line == null) {
            throw new IOException("the test server exited before printing its address");
        }
        JsonNode v = JSON.readTree(line);
        Map<String, String> keys = new HashMap<>();
        v.get("keys").properties().forEach(e -> keys.put(e.getKey(), e.getValue().stringValue()));
        keys.put("none", null);
        return new Server(v.get("url").stringValue(), v.get("admin").stringValue(), keys, p);
    }

    /** A reply from a fake server. */
    record Reply(int status, Map<String, String> headers, String body) {
        static Reply json(int status, String body) {
            return new Reply(status, Map.of("Content-Type", "application/json"), body);
        }

        Reply with(String k, String v) {
            Map<String, String> h = new HashMap<>(headers);
            h.put(k, v);
            return new Reply(status, h, body);
        }
    }

    /** A request a fake server got. */
    record Got(String path, Map<String, List<String>> headers, String body) {
        String header(String k) {
            for (var e : headers.entrySet()) {
                if (e.getKey().equalsIgnoreCase(k)) {
                    return e.getValue().getFirst();
                }
            }
            return null;
        }
    }

    interface Answer {
        Reply reply(int n, Got req);
    }

    /** An HTTP server that answers request n (from 1) with answer(n, request), and records each. */
    static final class Fake implements AutoCloseable {
        final String url;
        final List<Got> got = new CopyOnWriteArrayList<>();
        private final HttpServer server;

        Fake(Answer answer) throws IOException {
            server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
            AtomicInteger n = new AtomicInteger();
            server.createContext("/", ex -> {
                String body = new String(ex.getRequestBody().readAllBytes(), StandardCharsets.UTF_8);
                Got g = new Got(ex.getRequestURI().getPath(), Map.copyOf(ex.getRequestHeaders()), body);
                got.add(g);
                Reply r = answer.reply(n.incrementAndGet(), g);
                r.headers().forEach((k, v) -> ex.getResponseHeaders().set(k, v));
                byte[] out = r.body().getBytes(StandardCharsets.UTF_8);
                ex.sendResponseHeaders(r.status(), out.length == 0 ? -1 : out.length);
                try (OutputStream os = ex.getResponseBody()) {
                    os.write(out);
                }
            });
            server.start();
            url = "http://127.0.0.1:" + server.getAddress().getPort();
        }

        int count() {
            return got.size();
        }

        @Override
        public void close() {
            server.stop(0);
        }
    }

    interface RawAnswer {
        void answer(Socket s) throws IOException;
    }

    /** A TCP server that reads one HTTP request per connection, counts it, then hands the socket to answer. */
    static final class Raw implements AutoCloseable {
        final String url;
        final AtomicInteger requests = new AtomicInteger();
        private final ServerSocket ss;

        Raw(RawAnswer answer) throws IOException {
            ss = new ServerSocket(0, 50, java.net.InetAddress.getLoopbackAddress());
            url = "http://127.0.0.1:" + ss.getLocalPort();
            Thread.ofVirtual().start(() -> {
                while (!ss.isClosed()) {
                    try {
                        Socket s = ss.accept();
                        Thread.ofVirtual().start(() -> {
                            try (s) {
                                if (readRequest(s.getInputStream())) {
                                    requests.incrementAndGet();
                                    answer.answer(s);
                                }
                            } catch (IOException e) {
                                // the client went away
                            }
                        });
                    } catch (IOException e) {
                        return;
                    }
                }
            });
        }

        int port() {
            return ss.getLocalPort();
        }

        @Override
        public void close() throws IOException {
            ss.close();
        }
    }

    /** Reads one HTTP request; false if the connection closed before a whole one came. */
    static boolean readRequest(InputStream in) throws IOException {
        StringBuilder head = new StringBuilder();
        int c;
        while (!head.toString().endsWith("\r\n\r\n")) {
            if ((c = in.read()) < 0) {
                return false;
            }
            head.append((char) c);
        }
        int len = 0;
        for (String l : head.toString().split("\r\n")) {
            if (l.toLowerCase(java.util.Locale.ROOT).startsWith("content-length:")) {
                len = Integer.parseInt(l.substring(15).trim());
            }
        }
        return in.readNBytes(len).length == len;
    }

    /** A port nothing listens on. */
    static int closedPort() throws IOException {
        try (ServerSocket s = new ServerSocket(0)) {
            return s.getLocalPort();
        }
    }

    static Duration since(Instant t) {
        return Duration.between(t, Instant.now());
    }
}
