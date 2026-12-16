package io.github.chandanpasunoori.tupl;

import io.github.chandanpasunoori.tupl.Tupl.*;
import java.io.IOException;
import java.net.ConnectException;
import java.net.URI;
import java.net.URISyntaxException;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.net.http.HttpTimeoutException;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayDeque;
import java.util.Arrays;
import java.util.Deque;
import java.util.Iterator;
import java.util.List;
import java.util.NoSuchElementException;
import java.util.Spliterator;
import java.util.Spliterators;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.ThreadLocalRandom;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.function.Consumer;
import java.util.function.Function;
import java.util.stream.Stream;
import java.util.stream.StreamSupport;
import tools.jackson.databind.JsonNode;
import tools.jackson.databind.node.ObjectNode;

/**
 * A connection to a tupl server. Safe for concurrent use; on Java 21 a blocking call per virtual thread is cheap.
 *
 * <p>A check is allowed only when the server answers RESULT_HAS_PERMISSION; any other answer, an unknown one
 * included, is a denial. Every request has a timeout (10s by default; for a stream, each page) that bounds the whole
 * exchange, and nothing is sent after it. Reads are retried on unavailable and aborted; writes only when nothing was
 * written. The key never appears in the client's or its errors' printed forms.
 */
public final class Client implements AutoCloseable {
    /** The client's version, sent in its User-Agent. */
    public static final String VERSION = "0.0.0";

    private static final int ATTEMPTS = 3;

    private final String url;
    // Holds the key: a lambda shows nothing when the client is printed or inspected.
    private final Consumer<HttpRequest.Builder> auth;
    private final Duration timeout;
    private final int pageSize;
    private final Duration backoff;
    private final Consistency consistency;
    private final Instant deadline;
    private final HttpClient http;
    private final boolean owned;

    private Client(String url, Consumer<HttpRequest.Builder> auth, Duration timeout, int pageSize, Duration backoff,
            Consistency consistency, Instant deadline, HttpClient http, boolean owned) {
        this.url = url;
        this.auth = auth;
        this.timeout = timeout;
        this.pageSize = pageSize;
        this.backoff = backoff;
        this.consistency = consistency;
        this.deadline = deadline;
        this.http = http;
        this.owned = owned;
    }

    /** A client of the server at {@code url}, with {@code key} (or null for none). */
    public static Client create(String url, String key) {
        return builder(url).key(key).build();
    }

    public static Builder builder(String url) {
        return new Builder(url);
    }

    /** Builds a {@link Client}. */
    public static final class Builder {
        private final String url;
        private String key;
        private Duration timeout = Duration.ofSeconds(10);
        private int pageSize;
        private Duration backoff = Duration.ofMillis(100);
        private HttpClient http;

        private Builder(String url) {
            this.url = url;
        }

        public Builder key(String key) {
            this.key = key;
            return this;
        }

        /** The timeout of each request. Default 10s. */
        public Builder timeout(Duration d) {
            this.timeout = Tupl.need(d, "the timeout");
            return this;
        }

        /** How many results each page of read and the lookups asks for. Default: the server's maximum. */
        public Builder pageSize(int n) {
            this.pageSize = n;
            return this;
        }

        /** The first retry's maximum wait; later ones double it, up to 2s. Default 100ms. */
        public Builder retryBackoff(Duration d) {
            this.backoff = Tupl.need(d, "the retry backoff");
            return this;
        }

        /** The HTTP client requests go through. It should speak HTTP/1.1. */
        public Builder httpClient(HttpClient http) {
            this.http = http;
            return this;
        }

        public Client build() {
            // A bad URL is the caller's mistake, not a server that's down: it
            // fails here, and is never retried.
            URI u = null;
            try {
                u = url == null ? null : new URI(url);
            } catch (URISyntaxException e) {
                u = null;
            }
            // Schemes are case-insensitive. A path prefix is fine; a query or
            // a fragment would end up before the path, and a user or password
            // would stand in for the key. The message never shows the URL,
            // which may hold a password.
            if (u == null || !("http".equalsIgnoreCase(u.getScheme()) || "https".equalsIgnoreCase(u.getScheme())) || u.getHost() == null
                    || url.indexOf('?') >= 0 || url.indexOf('#') >= 0 || hasCredentials(url)) {
                throw TuplException.invalid("the URL must be http:// or https:// with a host, and no user, password, query or fragment");
            }
            // A key is visible ASCII (0x21-0x7E), all the server puts in one;
            // the message never shows the key, nor where in it the bad
            // character was.
            if (key != null && key.chars().anyMatch(c -> c < 0x21 || c > 0x7e)) {
                throw TuplException.invalid("the key must be visible ASCII, with no space or control character; a key read from a file may end in a newline");
            }
            if (backoff.isNegative() || backoff.isZero()) {
                throw TuplException.invalid("the retry backoff must be positive");
            }
            if (timeout.isNegative() || timeout.isZero()) {
                throw TuplException.invalid("the timeout must be positive");
            }
            if (pageSize < 0) {
                throw TuplException.invalid("the page size must not be negative");
            }
            String bearer = key == null || key.isEmpty() ? null : "Bearer " + key;
            Consumer<HttpRequest.Builder> auth = b -> {
                if (bearer != null) {
                    b.header("Authorization", bearer);
                }
            };
            // HTTP/1.1: no h2c upgrade on plain http, which the server doesn't need.
            HttpClient h = http != null ? http : HttpClient.newBuilder().version(HttpClient.Version.HTTP_1_1).build();
            return new Client(url.replaceAll("/+$", ""), auth, timeout, pageSize, backoff, Tupl.latest(), null, h, http == null);
        }

        @Override
        public String toString() {
            return "tupl.Client.Builder(" + url + ")";
        }
    }

    /** A view of the client whose reads have consistency {@code c}. */
    public Client using(Consistency c) {
        return new Client(url, auth, timeout, pageSize, backoff, Tupl.need(c, "the consistency"), deadline, http, false);
    }

    /** A view of the client whose calls end by {@code d}, or sooner at the timeout. */
    public Client withDeadline(Instant d) {
        return new Client(url, auth, timeout, pageSize, backoff, consistency, Tupl.need(d, "the deadline"), http, false);
    }

    @Override
    public String toString() {
        return "tupl.Client(" + url + ")";
    }

    /** Closes the HTTP client, if this client made it. */
    @Override
    public void close() {
        if (owned) {
            http.close();
        }
    }

    private enum Kind {
        READ,
        WRITE
    }

    /** A failed exchange, and whether its request was sent. */
    private record Failed(TuplException err, boolean sent) {}

    // Whether the URL has a user or a password: an @ between :// and the path.
    static boolean hasCredentials(String url) {
        int i = url.indexOf("://");
        String rest = i < 0 ? "" : url.substring(i + 3);
        int slash = rest.indexOf('/');
        return (slash < 0 ? rest : rest.substring(0, slash)).indexOf('@') >= 0;
    }

    // The call's deadline on the monotonic clock: the timeout, or the view's
    // deadline if sooner, converted once. A far-off deadline or a timeout of
    // centuries saturates instead of overflowing.
    private long deadlineNanos() {
        long now = System.nanoTime();
        long d = plus(now, nanos(timeout));
        if (deadline != null) {
            d = Math.min(d, plus(now, nanos(Duration.between(Instant.now(), deadline))));
        }
        return d;
    }

    private static long nanos(Duration d) {
        try {
            return d.toNanos();
        } catch (ArithmeticException e) {
            return d.isNegative() ? Long.MIN_VALUE : Long.MAX_VALUE;
        }
    }

    private static long plus(long a, long b) {
        try {
            return Math.addExact(a, b);
        } catch (ArithmeticException e) {
            return b > 0 ? Long.MAX_VALUE : Long.MIN_VALUE;
        }
    }

    private ObjectNode call(Kind kind, String path, ObjectNode body) {
        long d = deadlineNanos();
        byte[] bytes = Wire.JSON.writeValueAsBytes(body);
        for (int attempt = 1; ; attempt++) {
            long left = d - System.nanoTime();
            if (left <= 0) {
                throw new TuplException(Code.DEADLINE_EXCEEDED, "the call's deadline passed");
            }
            Failed f;
            try {
                return exchange(path, bytes, left);
            } catch (FailedException e) {
                f = e.failed;
            }
            if (attempt == ATTEMPTS || !retryable(kind, f)) {
                throw f.err();
            }
            // Full jitter: a random wait up to base * 2^(attempt-1), capped at
            // 2s. The base is capped first, so a huge one can't overflow.
            long most = Duration.ofSeconds(2).toNanos();
            long cap = Math.min(Math.min(nanos(backoff), most) << (attempt - 1), most);
            long wait = ThreadLocalRandom.current().nextLong(cap + 1);
            if (System.nanoTime() + wait >= d) {
                throw f.err();
            }
            try {
                TimeUnit.NANOSECONDS.sleep(wait);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                throw new TuplException(Code.CANCELED, "the call was interrupted");
            }
        }
    }

    /**
     * A read can always be sent again. A write only when nothing was written: the server aborted it because the
     * schema changed, or no connection was made. An unavailable after a write was sent is an unknown outcome: a retry
     * could undo a revoke made in between.
     */
    private static boolean retryable(Kind kind, Failed f) {
        if (f.err().code() == Code.ABORTED) {
            return kind == Kind.READ || "schema_changed".equals(f.err().reason());
        }
        return f.err().code() == Code.UNAVAILABLE && (kind == Kind.READ || !f.sent());
    }

    private static final class FailedException extends Exception {
        private static final long serialVersionUID = 1L;
        private final transient Failed failed;

        FailedException(TuplException err, boolean sent) {
            super(null, null, false, false);
            this.failed = new Failed(err, sent);
        }
    }

    // java.net.http's request timeout ends at the response headers, so the
    // whole exchange is waited for only until the deadline, then cancelled:
    // a slow body, a slow lookup or a slow connect all end there, and
    // nothing is sent after it.
    private ObjectNode exchange(String path, byte[] body, long leftNanos) throws FailedException {
        HttpRequest.Builder b = HttpRequest.newBuilder(URI.create(url + "/tupl.v1." + path))
                .POST(HttpRequest.BodyPublishers.ofByteArray(body))
                .timeout(Duration.ofNanos(leftNanos))
                .header("Content-Type", "application/json")
                .header("Connect-Protocol-Version", "1")
                .header("User-Agent", "tupl-java/" + VERSION);
        // Connect allows 10 digits; past that, as connect-go does, the header
        // is left off.
        long ms = Math.max(1, TimeUnit.NANOSECONDS.toMillis(leftNanos));
        if (ms <= 9_999_999_999L) {
            b.header("Connect-Timeout-Ms", Long.toString(ms));
        }
        auth.accept(b);
        CompletableFuture<HttpResponse<byte[]>> f = http.sendAsync(b.build(), HttpResponse.BodyHandlers.ofByteArray());
        HttpResponse<byte[]> resp;
        try {
            resp = f.get(leftNanos, TimeUnit.NANOSECONDS);
        } catch (TimeoutException e) {
            f.cancel(true);
            throw new FailedException(new TuplException(Code.DEADLINE_EXCEEDED, "the call's deadline passed"), true);
        } catch (InterruptedException e) {
            f.cancel(true);
            Thread.currentThread().interrupt();
            throw new FailedException(new TuplException(Code.CANCELED, "the call was interrupted"), true);
        } catch (ExecutionException e) {
            throw transportError(e.getCause());
        }
        try {
            return Wire.reply(resp.statusCode(), resp.headers(), resp.body());
        } catch (TuplException e) {
            throw new FailedException(e, true);
        }
    }

    /** The error a failed exchange is, and whether the request was sent: only a connection never made means not. */
    private static FailedException transportError(Throwable t) {
        boolean connect = false;
        for (Throwable c = t; c != null; c = c.getCause()) {
            if (c instanceof HttpTimeoutException) {
                return new FailedException(new TuplException(Code.DEADLINE_EXCEEDED, "the call's deadline passed"), true);
            }
            connect |= c instanceof ConnectException;
        }
        String msg = t.getClass().getSimpleName() + (t.getMessage() == null ? "" : ": " + t.getMessage());
        if (!(t instanceof IOException) && !connect) {
            msg = "the exchange failed: " + msg;
        }
        return new FailedException(new TuplException(Code.UNAVAILABLE, msg), !connect);
    }

    private <T> Stream<T> pages(String path, ObjectNode body, Function<JsonNode, List<T>> items) {
        Iterator<T> it = new Iterator<>() {
            private final Deque<T> buf = new ArrayDeque<>();
            private String cursor = "";
            private boolean done;
            // An error to throw once the page's items are out.
            private TuplException err;

            @Override
            public boolean hasNext() {
                if (buf.isEmpty() && err != null) {
                    TuplException e = err;
                    err = null;
                    throw e;
                }
                while (buf.isEmpty() && !done) {
                    ObjectNode page = body.deepCopy();
                    page.set("consistency", Wire.consistency(consistency));
                    page.put("limit", pageSize);
                    page.put("cursor", cursor);
                    ObjectNode m;
                    try {
                        m = call(Kind.READ, path, page);
                        buf.addAll(items.apply(m));
                    } catch (TuplException e) {
                        // A paged read ends after an error, a page that
                        // doesn't read included, so a loop that goes on
                        // doesn't send the same page forever.
                        done = true;
                        throw e;
                    }
                    String next = Wire.text(m, "nextCursor");
                    // A server that answers with the cursor it was sent would
                    // make this page forever. Ours always moves it: it encodes
                    // the last key.
                    if (!next.isEmpty() && next.equals(cursor)) {
                        done = true;
                        err = new TuplException(Code.INTERNAL, "the server answered with the cursor it was sent, so the read would never end");
                        return hasNext();
                    }
                    cursor = next;
                    done = cursor.isEmpty();
                }
                return !buf.isEmpty();
            }

            @Override
            public T next() {
                if (!hasNext()) {
                    throw new NoSuchElementException();
                }
                return buf.removeFirst();
            }
        };
        return StreamSupport.stream(Spliterators.spliteratorUnknownSize(it, Spliterator.ORDERED | Spliterator.NONNULL), false);
    }

    /**
     * Whether the request is allowed. A conditional answer, one that rests on caveat context the request doesn't give,
     * is false: {@link #decide} tells it from a denial.
     */
    public boolean check(CheckRequest r) {
        return Wire.allowed(call(Kind.READ, "PermissionsService/Check", Wire.check(consistency, Tupl.need(r, "the check"), false)));
    }

    /** Whether the request is allowed, denied, or conditional, and for conditional the caveat parameters its context lacks. */
    public Decision decide(CheckRequest r) {
        return Wire.decision(call(Kind.READ, "PermissionsService/Check", Wire.check(consistency, Tupl.need(r, "the check"), false)));
    }

    /** Whether the request is allowed, and why. */
    public Explained explain(CheckRequest r) {
        ObjectNode m = call(Kind.READ, "PermissionsService/Check", Wire.check(consistency, Tupl.need(r, "the check"), true));
        JsonNode e = m.get("explanation");
        return new Explained(Wire.allowed(m), e != null && e.isObject() ? Wire.explanationIn(e) : null);
    }

    /** Answers several requests at one revision. Fails if any fails. */
    public List<Boolean> checkAll(List<CheckRequest> rs) {
        Tupl.need(rs, "the checks");
        return Wire.checkAllReply(call(Kind.READ, "PermissionsService/BulkCheck", Wire.checkAll(consistency, rs)), rs.size());
    }

    /** Writes relationships, leaving existing ones in place. Returns the write's token. */
    public String grant(Relationship... rels) {
        return write(Tupl.touch(rels));
    }

    /** Deletes relationships; missing ones are ignored. Returns the write's token. */
    public String revoke(Relationship... rels) {
        return write(Tupl.delete(rels));
    }

    /** Applies updates and conditions atomically. Returns the write's token. */
    public String write(WriteOp... ops) {
        return Wire.text(call(Kind.WRITE, "RelationshipsService/WriteRelationships", Wire.write(Arrays.asList(Tupl.need(ops, "the write ops")))), "writtenAt");
    }

    /** The relationships that match {@code f}, in key order, fetched a page at a time. */
    public Stream<Relationship> read(Filter f) {
        ObjectNode body = Wire.obj();
        body.set("filter", Wire.filter(Tupl.need(f, "the filter")));
        return pages("RelationshipsService/ReadRelationships", body, m -> Wire.list(m, "relationships").stream().map(Wire::relationshipIn).toList());
    }

    /** The ids of the resources the request's subject has the permission on, in id order: those allowed, not those conditional. */
    public Stream<String> lookup(LookupRequest r) {
        Tupl.need(r, "the lookup");
        ObjectNode body = Wire.obj().put("resourceType", r.resourceType()).put("permission", r.permission());
        body.set("subject", Wire.subject(r.subject()));
        Wire.context(body, r.context());
        return pages("PermissionsService/LookupResources", body, m -> Wire.list(m, "resourceIds").stream().map(JsonNode::stringValue).toList());
    }

    /**
     * The subjects of the request's type with the permission on its resource, in id order: those allowed, not those
     * conditional. A last subject with id {@code *} means every other subject of the type has it too.
     */
    public Stream<Subject> lookupSubjects(SubjectsRequest r) {
        Tupl.need(r, "the subject lookup");
        ObjectNode body = Wire.obj().put("permission", r.permission()).put("subjectType", r.subjectType());
        body.set("resource", Wire.object(r.resource()));
        Wire.context(body, r.context());
        return pages("PermissionsService/LookupSubjects", body, m -> {
            List<Subject> out = new java.util.ArrayList<>(Wire.list(m, "subjectIds").stream().map(id -> Tupl.object(r.subjectType(), id.stringValue())).toList());
            JsonNode everyone = m.get("everyoneElse");
            if (Wire.text(m, "nextCursor").isEmpty() && everyone != null && everyone.booleanValue()) {
                out.add(Tupl.everyone(r.subjectType()));
            }
            return out;
        });
    }

    /** The tree of a relation or permission on an object. */
    public Tree expand(String type, String id, String relation) {
        ObjectNode body = Wire.obj();
        body.set("consistency", Wire.consistency(consistency));
        body.set("resource", Wire.object(new ObjectRef(type, id)));
        body.put("relation", Tupl.need(relation, "the relation"));
        return Wire.treeIn(call(Kind.READ, "PermissionsService/Expand", body).get("tree"));
    }

    /** The schema's text, and the token it was read at. */
    public SchemaRead readSchema() {
        ObjectNode body = Wire.obj();
        body.set("consistency", Wire.consistency(consistency));
        ObjectNode m = call(Kind.READ, "SchemaService/ReadSchema", body);
        return new SchemaRead(Wire.text(m, "schema"), Wire.text(m, "readAt"));
    }

    /** Stores a new schema. It fails if the change orphans stored relationships, unless forced. */
    public SchemaResult writeSchema(String schema, SchemaOptions opts) {
        Tupl.need(opts, "the schema options");
        ObjectNode body = Wire.obj().put("schema", Tupl.need(schema, "the schema")).put("force", opts.force()).put("dryRun", opts.dryRun());
        return Wire.schemaResult(call(Kind.WRITE, "SchemaService/WriteSchema", body));
    }
}
