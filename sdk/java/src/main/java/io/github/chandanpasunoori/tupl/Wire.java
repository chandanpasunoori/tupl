package io.github.chandanpasunoori.tupl;

import io.github.chandanpasunoori.tupl.Tupl.*;
import java.net.http.HttpHeaders;
import java.util.ArrayList;
import java.util.List;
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

    static ObjectNode relationship(Relationship r) {
        ObjectNode o = obj();
        o.set("resource", object(r.resource()));
        o.put("relation", r.relation());
        o.set("subject", subject(r.subject()));
        return o;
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

    static Relationship relationshipIn(JsonNode v) {
        return new Relationship(objectIn(v.get("resource")), text(v, "relation"), subjectIn(v.get("subject")));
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
                text(v, "note"), children, integer(v, "more"));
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
