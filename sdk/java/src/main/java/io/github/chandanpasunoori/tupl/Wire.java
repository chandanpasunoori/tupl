package io.github.chandanpasunoori.tupl;

import io.github.chandanpasunoori.tupl.Tupl.*;
import java.net.http.HttpHeaders;
import java.time.DateTimeException;
import java.time.Instant;
import java.time.LocalDateTime;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import tools.jackson.core.JacksonException;
import tools.jackson.databind.JsonNode;
import tools.jackson.databind.json.JsonMapper;
import tools.jackson.databind.node.ArrayNode;
import tools.jackson.databind.node.ObjectNode;

/** The server's JSON, read and written field by field, and how a reply becomes an error. */
final class Wire {
    private Wire() {}

    static final JsonMapper JSON = JsonMapper.builder().build();

    static ObjectNode obj() {
        return JSON.createObjectNode();
    }

    /** Connect's code for an HTTP status without a Connect error. */
    static Code statusCode(int status) {
        return switch (status) {
            case 400 -> Code.INTERNAL;
            case 401 -> Code.UNAUTHENTICATED;
            case 403 -> Code.PERMISSION_DENIED;
            case 404 -> Code.UNIMPLEMENTED;
            case 429, 502, 503, 504 -> Code.UNAVAILABLE;
            default -> Code.UNKNOWN;
        };
    }

    /** The message of a reply, or the error it is, read as Connect reads it. */
    static ObjectNode reply(int status, HttpHeaders headers, byte[] body) {
        String requestId = headers.firstValue("tupl-request-id").orElse("");
        boolean isJson = headers.firstValue("content-type").orElse("").toLowerCase(java.util.Locale.ROOT).startsWith("application/json");
        JsonNode m = null;
        if (isJson) {
            try {
                m = JSON.readTree(body);
            } catch (RuntimeException e) {
                m = null;
            }
        }
        if (status < 200 || status >= 300) {
            // A Connect error is a JSON object in a reply labelled JSON.
            // Anything else, such as a proxy's page, gets Connect's code for
            // the status, and its headers count for nothing.
            if (m == null || !m.isObject()) {
                throw new TuplException(statusCode(status), "HTTP " + status, "", requestId);
            }
            String name = text(m, "code");
            Code code = Code.known(name) ? Code.fromName(name) : Code.UNKNOWN;
            String message = m.has("message") && m.get("message").isString() ? m.get("message").stringValue() : "HTTP " + status;
            throw new TuplException(code, message, headers.firstValue("tupl-error-reason").orElse(""), requestId);
        }
        if (!isJson) {
            throw new TuplException(Code.UNKNOWN, "the server sent HTTP " + status + " with Content-Type "
                    + headers.firstValue("content-type").orElse("none"), "", requestId);
        }
        if (m == null || !m.isObject()) {
            throw new TuplException(Code.INTERNAL, "the server's reply isn't a JSON object", "", requestId);
        }
        return (ObjectNode) m;
    }

    /** The deny-unless-explicit rule: only RESULT_HAS_PERMISSION allows. */
    static boolean allowed(JsonNode m) {
        return "RESULT_HAS_PERMISSION".equals(text(m, "result"));
    }

    /**
     * A check's answer: allowed only as {@link #allowed} says, conditional only for RESULT_CONDITIONAL, with the
     * parameters it names as missing, and anything else denied.
     */
    static Decision decision(JsonNode m) {
        if (allowed(m)) {
            return new Decision(Result.ALLOWED, List.of());
        }
        if ("RESULT_CONDITIONAL".equals(text(m, "result"))) {
            List<String> missing = new ArrayList<>();
            list(m, "missingContext").forEach(v -> missing.add(v.isString() ? v.stringValue() : ""));
            return new Decision(Result.CONDITIONAL, missing);
        }
        return new Decision(Result.DENIED, List.of());
    }

    static String text(JsonNode m, String k) {
        JsonNode v = m == null ? null : m.get(k);
        return v != null && v.isString() ? v.stringValue() : "";
    }

    static int integer(JsonNode m, String k) {
        JsonNode v = m == null ? null : m.get(k);
        return v != null && v.isNumber() ? v.intValue() : 0;
    }

    static List<JsonNode> list(JsonNode m, String k) {
        List<JsonNode> out = new ArrayList<>();
        JsonNode v = m == null ? null : m.get(k);
        if (v != null && v.isArray()) {
            v.forEach(out::add);
        }
        return out;
    }

    static ObjectNode consistency(Consistency c) {
        ObjectNode o = obj();
        switch (c) {
            case AtLeast a -> o.put("atLeastAsFresh", a.token());
            case Exact e -> o.put("atExactSnapshot", e.token());
            case Full f -> o.put("fullyConsistent", true);
            case Latest l -> o.put("minimizeLatency", true);
        }
        return o;
    }

    static ObjectNode object(ObjectRef o) {
        return obj().put("type", o.type()).put("id", o.id());
    }

    static ObjectNode subject(Subject s) {
        ObjectNode o = obj().put("type", s.type()).put("id", s.id());
        if (!s.relation().isEmpty()) {
            o.put("relation", s.relation());
        }
        return o;
    }

    /** A relationship on the wire, with expiresAt only when it expires, and caveat only when it has one. */
    static ObjectNode relationship(Relationship r) {
        ObjectNode o = obj();
        o.set("resource", object(r.resource()));
        o.put("relation", r.relation());
        o.set("subject", subject(r.subject()));
        if (r.expiresAt() != null) {
            o.put("expiresAt", expiration(r));
        }
        if (r.caveat() != null) {
            ObjectNode c = obj().put("name", r.caveat().name());
            context(c, r.caveat().context());
            o.set("caveat", c);
        }
        return o;
    }

    /** Sets {@code context} on {@code o}, as a JSON object, only when it sets something. */
    static void context(ObjectNode o, Map<String, Object> context) {
        if (!context.isEmpty()) {
            o.set("context", JSON.valueToTree(context));
        }
    }

    /**
     * {@code m} as a caveat context: what JSON makes of it, as plain values (String, Boolean, Number, null, List, Map),
     * unmodifiable, with the keys of every object sorted. Null is empty. A value JSON can't hold is invalid_argument.
     */
    static Map<String, Object> context(Map<String, ?> m, String what) {
        if (m == null) {
            return Map.of();
        }
        JsonNode v;
        try {
            v = JSON.valueToTree(m);
        } catch (JacksonException e) {
            throw TuplException.invalid(what + " isn't JSON: " + e.getOriginalMessage());
        }
        return contextOf(v);
    }

    @SuppressWarnings("unchecked")
    private static Map<String, Object> contextOf(JsonNode v) {
        return (Map<String, Object>) plain(v);
    }

    private static Object plain(JsonNode v) {
        if (v.isObject()) {
            Map<String, Object> m = new TreeMap<>();
            v.properties().forEach(e -> m.put(e.getKey(), plain(e.getValue())));
            return Collections.unmodifiableMap(m);
        }
        if (v.isArray()) {
            List<Object> l = new ArrayList<>();
            v.forEach(x -> l.add(plain(x)));
            return Collections.unmodifiableList(l);
        }
        if (v.isNull()) {
            return null;
        }
        if (v.isBoolean()) {
            return v.booleanValue();
        }
        if (v.isNumber()) {
            return v.numberValue();
        }
        // A string, or what JSON writes as one, such as bytes in base64.
        return v.asString();
    }

    /** A context as compact JSON, keys in the order it keeps them: sorted. */
    static String compact(Map<String, Object> context) {
        return JSON.writeValueAsString(context);
    }

    /** 9999-12-31T23:59:59.999999Z, the last time RFC 3339 can write to the microsecond. */
    static final Instant LAST = Instant.ofEpochSecond(253402300799L, 999_999_000);

    /** A relationship's expiration as the server takes it, or invalid_argument for one it can't keep exactly. */
    private static String expiration(Relationship r) {
        Instant t = r.expiresAt();
        if (!t.isAfter(Instant.EPOCH) || t.isAfter(LAST)) {
            throw TuplException.invalid(r + ": an expiration must be after 1970-01-01T00:00:00Z and before the year 10000");
        }
        if (t.getNano() % 1000 != 0) {
            throw TuplException.invalid(r + ": an expiration is kept to the microsecond, and this one has nanoseconds");
        }
        return time(t);
    }

    /** {@code t} in RFC 3339, in UTC, exactly: the fraction has no trailing zeros, and a whole second has none. */
    static String time(Instant t) {
        // ISO_INSTANT writes 0, 3, 6 or 9 fractional digits.
        String s = DateTimeFormatter.ISO_INSTANT.format(t);
        int dot = s.lastIndexOf('.');
        if (dot < 0) {
            return s;
        }
        int end = s.length() - 1;
        while (end > dot + 1 && s.charAt(end - 1) == '0') {
            end--;
        }
        return s.substring(0, end) + "Z";
    }

    // YYYY-MM-DDTHH:MM:SS, a fraction of 1 to 9 digits, and Z or an offset. \d is ASCII only.
    private static final Pattern RFC3339 = Pattern.compile(
            "(\\d{4})-(\\d{2})-(\\d{2})T(\\d{2}):(\\d{2}):(\\d{2})(?:\\.(\\d{1,9}))?(?:Z|([+-])(\\d{2}):(\\d{2}))");

    /**
     * A reply's expiresAt. It must be an RFC 3339 time of a date and time that exist, with zeros past the sixth
     * fractional digit, after the epoch and before the year 10000. Anything else is an error, never a relationship that
     * silently doesn't expire.
     */
    static Instant expirationIn(JsonNode v) {
        Instant t = v.isString() ? parseTime(v.stringValue()) : null;
        if (t == null) {
            throw new TuplException(Code.INTERNAL, "the server sent expiresAt " + v + ", not an RFC 3339 time after 1970 to the microsecond");
        }
        return t;
    }

    private static Instant parseTime(String s) {
        Matcher m = RFC3339.matcher(s);
        if (!m.matches()) {
            return null;
        }
        String frac = m.group(7) == null ? "" : m.group(7);
        if (frac.length() > 6 && !frac.substring(6).chars().allMatch(c -> c == '0')) {
            return null;
        }
        long seconds;
        try {
            seconds = LocalDateTime.of(num(m, 1), num(m, 2), num(m, 3), num(m, 4), num(m, 5), num(m, 6)).toEpochSecond(ZoneOffset.UTC);
        } catch (DateTimeException e) {
            return null;
        }
        if (m.group(8) != null) {
            int hours = num(m, 9);
            int minutes = num(m, 10);
            if (hours > 23 || minutes > 59) {
                return null;
            }
            int offset = hours * 3600 + minutes * 60;
            seconds -= m.group(8).equals("-") ? -offset : offset;
        }
        int micros = Integer.parseInt((frac + "000000").substring(0, 6));
        Instant t = Instant.ofEpochSecond(seconds, micros * 1000L);
        return t.isAfter(Instant.EPOCH) && !t.isAfter(LAST) ? t : null;
    }

    private static int num(Matcher m, int group) {
        return Integer.parseInt(m.group(group));
    }

    static ObjectNode filter(Filter f) {
        ObjectNode o = obj();
        if (!f.resourceType().isEmpty()) {
            o.put("resourceType", f.resourceType());
        }
        if (!f.resourceId().isEmpty()) {
            o.put("resourceId", f.resourceId());
        }
        if (!f.relation().isEmpty()) {
            o.put("relation", f.relation());
        }
        if (f.subject() != null) {
            SubjectFilter s = f.subject();
            ObjectNode sub = obj().put("type", s.type());
            if (!s.id().isEmpty()) {
                sub.put("id", s.id());
            }
            // An empty relation is meaningful: plain subjects only.
            if (s.relation() != null) {
                sub.put("relation", s.relation());
            }
            if (s.nonWildcard()) {
                sub.put("nonWildcard", true);
            }
            o.set("subject", sub);
        }
        return o;
    }

    static ObjectNode check(Consistency c, CheckRequest r, boolean explain) {
        ObjectNode o = obj();
        o.set("consistency", consistency(c));
        o.set("resource", object(r.resource()));
        o.put("permission", r.permission());
        o.set("subject", subject(r.subject()));
        o.put("explain", explain);
        legacy(o, r);
        context(o, r.context());
        return o;
    }

    // A check's other decision: true and false are both decisions, so the field is there only when it was set.
    private static void legacy(ObjectNode o, CheckRequest r) {
        if (r.legacyAllowed() != null) {
            o.put("legacyAllowed", r.legacyAllowed().booleanValue());
        }
    }

    static ObjectNode checkAll(Consistency c, List<CheckRequest> rs) {
        ObjectNode o = obj();
        o.set("consistency", consistency(c));
        ArrayNode items = o.putArray("items");
        for (CheckRequest r : rs) {
            ObjectNode it = obj();
            it.set("resource", object(Tupl.need(r, "a check").resource()));
            it.put("permission", r.permission());
            it.set("subject", subject(r.subject()));
            legacy(it, r);
            context(it, r.context());
            items.add(it);
        }
        return o;
    }

    static List<Boolean> checkAllReply(JsonNode m, int n) {
        List<JsonNode> results = list(m, "results");
        if (results.size() != n) {
            throw new TuplException(Code.INTERNAL, "the server answered " + results.size() + " of " + n + " checks");
        }
        List<Boolean> out = new ArrayList<>();
        for (int i = 0; i < n; i++) {
            JsonNode r = results.get(i);
            JsonNode e = r.get("error");
            if (e != null && e.isObject()) {
                String code = text(e, "code");
                throw new TuplException(code.isEmpty() ? Code.UNKNOWN : Code.fromName(code), "check " + i + ": " + text(e, "message"), text(e, "reason"), "");
            }
            out.add(allowed(r));
        }
        return out;
    }

    static ObjectNode write(List<WriteOp> ops) {
        ObjectNode o = obj();
        ArrayNode updates = o.putArray("updates");
        ArrayNode pre = o.putArray("preconditions");
        ArrayNode post = o.putArray("postconditions");
        for (WriteOp op : ops) {
            switch (Tupl.need(op, "a write op")) {
                case Touch t -> t.relationships().forEach(r -> updates.add(update("OP_TOUCH", r)));
                case Create c -> c.relationships().forEach(r -> updates.add(update("OP_CREATE", r)));
                case Delete d -> d.relationships().forEach(r -> updates.add(update("OP_DELETE", r)));
                case Require r -> pre.add(condition(r.filter(), "MUST_MATCH"));
                case Forbid f -> pre.add(condition(f.filter(), "MUST_NOT_MATCH"));
                case Ensure e -> post.add(condition(e.filter(), "MUST_MATCH"));
                case EnsureNone e -> post.add(condition(e.filter(), "MUST_NOT_MATCH"));
            }
        }
        return o;
    }

    private static ObjectNode update(String op, Relationship r) {
        ObjectNode o = obj().put("op", op);
        o.set("relationship", relationship(Tupl.need(r, "a relationship")));
        return o;
    }

    private static ObjectNode condition(Filter f, String must) {
        ObjectNode o = obj();
        o.set("filter", filter(f));
        o.put("must", must);
        return o;
    }

    static ObjectRef objectIn(JsonNode v) {
        return new ObjectRef(text(v, "type"), text(v, "id"));
    }

    static Subject subjectIn(JsonNode v) {
        return new Subject(text(v, "type"), text(v, "id"), text(v, "relation"));
    }

    /** A relationship from a reply; a missing or null expiresAt or caveat is none. */
    static Relationship relationshipIn(JsonNode v) {
        JsonNode at = v.get("expiresAt");
        Instant expiresAt = at == null || at.isNull() ? null : expirationIn(at);
        JsonNode c = v.get("caveat");
        Caveat caveat = c == null || c.isNull() ? null : caveatIn(c);
        return new Relationship(objectIn(v.get("resource")), text(v, "relation"), subjectIn(v.get("subject")), expiresAt, caveat);
    }

    /**
     * A reply's caveat: an object with a name, and a context that is an object, or missing or null for none. Anything
     * else is an error, never a relationship that silently has no condition.
     */
    static Caveat caveatIn(JsonNode c) {
        JsonNode name = c.isObject() ? c.get("name") : null;
        JsonNode context = c.isObject() ? c.get("context") : null;
        if (name == null || !name.isString() || name.stringValue().isEmpty() || (context != null && !context.isNull() && !context.isObject())) {
            throw new TuplException(Code.INTERNAL, "the server sent caveat " + c + ", not a caveat's name and a context that is an object");
        }
        return new Caveat(name.stringValue(), context == null || context.isNull() ? null : contextOf(context));
    }

    static Filter filterIn(JsonNode v) {
        JsonNode s = v == null ? null : v.get("subject");
        SubjectFilter sub = s == null || !s.isObject() ? null
                : new SubjectFilter(text(s, "type"), text(s, "id"), s.has("relation") ? text(s, "relation") : null,
                        s.has("nonWildcard") && s.get("nonWildcard").booleanValue());
        return new Filter(text(v, "resourceType"), text(v, "resourceId"), text(v, "relation"), sub);
    }

    static Explanation explanationIn(JsonNode v) {
        List<Explanation> children = new ArrayList<>();
        list(v, "children").forEach(c -> children.add(explanationIn(c)));
        JsonNode o = v.get("object");
        return new Explanation(text(v, "kind"), v.has("allowed") && v.get("allowed").booleanValue(),
                o != null && o.isObject() ? objectIn(o) : null, text(v, "relation"), text(v, "expr"), text(v, "relationship"),
                text(v, "note"), children, integer(v, "more"), flag(v, "conditional"));
    }

    /** A boolean field; missing, or anything but a boolean, is false. */
    static boolean flag(JsonNode m, String k) {
        JsonNode v = m == null ? null : m.get(k);
        return v != null && v.isBoolean() && v.booleanValue();
    }

    static Tree treeIn(JsonNode v) {
        List<Subject> subjects = new ArrayList<>();
        list(v, "subjects").forEach(s -> subjects.add(subjectIn(s)));
        List<Tree> children = new ArrayList<>();
        list(v, "children").forEach(c -> children.add(treeIn(c)));
        JsonNode o = v == null ? null : v.get("object");
        return new Tree(text(v, "kind"), o != null && o.isObject() ? objectIn(o) : null, text(v, "relation"), text(v, "expr"), subjects, children);
    }

    static SchemaResult schemaResult(JsonNode m) {
        List<String> warnings = new ArrayList<>();
        list(m, "warnings").forEach(w -> warnings.add(w.isString() ? w.stringValue() : ""));
        List<Orphans> orphans = new ArrayList<>();
        for (JsonNode g : list(m, "orphans")) {
            List<Relationship> sample = new ArrayList<>();
            list(g, "sample").forEach(r -> sample.add(relationshipIn(r)));
            orphans.add(new Orphans(text(g, "reason"), filterIn(g.get("filter")), integer(g, "count"), sample));
        }
        return new SchemaResult(text(m, "writtenAt"), warnings, orphans);
    }
}
