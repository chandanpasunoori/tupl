package io.github.chandanpasunoori.tupl;

import static io.github.chandanpasunoori.tupl.Tupl.*;
import static org.junit.jupiter.api.Assertions.*;

import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Instant;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.TreeSet;
import java.util.function.BiFunction;
import java.util.stream.Stream;
import org.junit.jupiter.api.DynamicTest;
import org.junit.jupiter.api.TestFactory;
import tools.jackson.databind.DeserializationFeature;
import tools.jackson.databind.JsonNode;
import tools.jackson.databind.PropertyNamingStrategies;
import tools.jackson.databind.json.JsonMapper;

/** The SDK conformance cases (sdk/conformance/cases) against a real server. See sdk/conformance/README.md. */
class ConformanceTest {
    // Unknown fields fail, so a misspelled field can't make a step check nothing.
    static final JsonMapper CASES = JsonMapper.builder()
            .enable(DeserializationFeature.FAIL_ON_UNKNOWN_PROPERTIES)
            .propertyNamingStrategy(PropertyNamingStrategies.SNAKE_CASE)
            .build();

    record Case(String name, Map<String, String> skip, Map<String, Integer> server, Map<String, Integer> limits, String schema,
            List<String> relationships, List<Step> steps) {}

    record Step(String op, String key, String consistency, boolean expiredDeadline, int pageSize, String error, String reason, String save,
            JsonNode want, String resource, String permission, String subject, List<CheckJson> checks, List<String> relationships,
            List<String> touch, List<String> create, List<String> delete, List<FilterJson> require, List<FilterJson> forbid,
            List<FilterJson> ensure, List<FilterJson> ensureNone, FilterJson filter, String resourceType, String subjectType, String relation,
            String schema, boolean force, boolean dryRun) {}

    record CheckJson(String resource, String permission, String subject) {}

    record FilterJson(String resourceType, String resourceId, String relation, SubjectJson subject) {}

    record SubjectJson(String type, String id, String relation, boolean nonWildcard) {}

    static ObjectRef object(String s) {
        int i = s.indexOf(':');
        return new ObjectRef(s.substring(0, i), s.substring(i + 1));
    }

    // Splits like the Go parser: the first ':', then '#' (never in ids).
    static Subject subject(String s) {
        ObjectRef o = object(s);
        int h = o.id().indexOf('#');
        return h < 0 ? new Subject(o.type(), o.id(), "") : new Subject(o.type(), o.id().substring(0, h), o.id().substring(h + 1));
    }

    static Relationship relationship(String s) {
        // '@' may appear in a subject id, but not before the relation ends.
        int h = s.indexOf('#');
        int at = s.indexOf('@', h);
        return new Relationship(object(s.substring(0, h)), s.substring(h + 1, at), subject(s.substring(at + 1)));
    }

    static Relationship[] rels(List<String> ss) {
        return ss.stream().map(ConformanceTest::relationship).toArray(Relationship[]::new);
    }

    static Filter filter(FilterJson f) {
        SubjectFilter sub = f.subject() == null ? null : new SubjectFilter(f.subject().type(), f.subject().id(), f.subject().relation(), f.subject().nonWildcard());
        return new Filter(f.resourceType(), f.resourceId(), f.relation(), sub);
    }

    static CheckRequest checkOf(String resource, String permission, String sub) {
        ObjectRef r = object(resource);
        return subject(sub).can(permission).on(r.type(), r.id());
    }

    static <T> List<T> or(List<T> v) {
        return v == null ? List.of() : v;
    }

    record Got(Object value, String token) {}

    static Got call(Client z, Step s) {
        return switch (s.op()) {
            case "check" -> new Got(z.check(checkOf(s.resource(), s.permission(), s.subject())), "");
            case "check_all" -> new Got(z.checkAll(s.checks().stream().map(c -> checkOf(c.resource(), c.permission(), c.subject())).toList()), "");
            case "explain" -> {
                Explained e = z.explain(checkOf(s.resource(), s.permission(), s.subject()));
                TreeSet<String> found = new TreeSet<>();
                walk(e.explanation(), found);
                for (String r : or(s.relationships())) {
                    assertTrue(found.contains(r), "the explanation doesn't show " + r + "; it shows " + found);
                }
                yield new Got(e.allowed(), "");
            }
            case "grant" -> new Got(null, z.grant(rels(s.relationships())));
            case "revoke" -> new Got(null, z.revoke(rels(s.relationships())));
            case "write" -> {
                List<WriteOp> ops = new ArrayList<>();
                if (!or(s.touch()).isEmpty()) ops.add(touch(rels(s.touch())));
                if (!or(s.create()).isEmpty()) ops.add(create(rels(s.create())));
                if (!or(s.delete()).isEmpty()) ops.add(delete(rels(s.delete())));
                or(s.require()).forEach(f -> ops.add(require(filter(f))));
                or(s.forbid()).forEach(f -> ops.add(forbid(filter(f))));
                or(s.ensure()).forEach(f -> ops.add(ensure(filter(f))));
                or(s.ensureNone()).forEach(f -> ops.add(ensureNone(filter(f))));
                yield new Got(null, z.write(ops.toArray(WriteOp[]::new)));
            }
            case "read" -> new Got(z.read(filter(s.filter())).map(Relationship::toString).toList(), "");
            case "lookup" -> new Got(z.lookup(subject(s.subject()).can(s.permission()).all(s.resourceType())).toList(), "");
            case "lookup_subjects" -> {
                ObjectRef r = object(s.resource());
                yield new Got(z.lookupSubjects(subjects(s.subjectType()).can(s.permission()).on(r.type(), r.id())).map(Subject::toString).toList(), "");
            }
            case "expand" -> {
                ObjectRef r = object(s.resource());
                TreeSet<String> found = new TreeSet<>();
                walk(z.expand(r.type(), r.id(), s.relation()), found);
                yield new Got(new ArrayList<>(found), "");
            }
            case "read_schema" -> {
                SchemaRead r = z.readSchema();
                yield new Got(r.schema(), r.token());
            }
            case "write_schema" -> {
                SchemaResult r = z.writeSchema(s.schema(), new SchemaOptions(s.force(), s.dryRun()));
                yield new Got(Map.of("orphans", r.orphans().stream().mapToInt(Orphans::count).sum(), "warnings", r.warnings().size()), r.token());
            }
            default -> throw new AssertionError("unknown op " + s.op());
        };
    }

    static void walk(Explanation e, TreeSet<String> found) {
        if (e == null) return;
        if (!e.relationship().isEmpty()) found.add(e.relationship());
        e.children().forEach(c -> walk(c, found));
    }

    static void walk(Tree t, TreeSet<String> found) {
        t.subjects().forEach(x -> found.add(x.toString()));
        t.children().forEach(c -> walk(c, found));
    }

    static void run(String file, Case c, BiFunction<String, Integer, Client> make) {
        Map<String, String> tokens = new HashMap<>();
        Client admin = make.apply("admin", 0);
        if (c.schema() != null && !c.schema().isEmpty()) tokens.put("schema", admin.writeSchema(c.schema(), SchemaOptions.NONE).token());
        if (!or(c.relationships()).isEmpty()) tokens.put("setup", admin.grant(rels(c.relationships())));
        for (int i = 0; i < c.steps().size(); i++) {
            Step s = c.steps().get(i);
            String at = file + " step " + i + " (" + s.op() + ")";
            String cons = s.consistency() == null ? "" : s.consistency();
            int colon = cons.indexOf(':');
            String mode = colon < 0 ? cons : cons.substring(0, colon);
            String tok = colon < 0 ? "" : cons.substring(colon + 1);
            if (tok.startsWith("$")) tok = tokens.get(tok.substring(1));
            Consistency consistency = switch (mode) {
                case "", "full" -> full();
                case "latest" -> latest();
                case "at_least" -> atLeast(tok);
                case "exact" -> exact(tok);
                default -> throw new AssertionError(at + ": unknown consistency " + mode);
            };
            Client z = make.apply(s.key() == null ? "admin" : s.key(), s.pageSize()).using(consistency);
            if (s.expiredDeadline()) z = z.withDeadline(Instant.now().minusSeconds(1));
            Got got;
            try {
                got = call(z, s);
            } catch (TuplException e) {
                assertNotNull(s.error(), at + ": " + e.getMessage());
                assertEquals(s.error(), e.code().toString(), at + ": " + e.getMessage());
                if (s.reason() != null) assertEquals(s.reason(), e.reason(), at + ": reason of " + e.getMessage());
                continue;
            }
            assertNull(s.error(), at + ": got " + got.value() + "; want error " + s.error());
            if (s.save() != null) tokens.put(s.save(), got.token());
            JsonNode want = s.want() != null ? s.want() : "read_schema".equals(s.op()) ? Support.JSON.valueToTree(c.schema()) : null;
            if (want != null) assertEquals(want, Support.JSON.valueToTree(got.value()), at);
        }
    }

    @TestFactory
    Stream<DynamicTest> conformance() throws Exception {
        Path dir = Support.root().resolve("sdk/conformance/cases");
        List<Path> files;
        try (Stream<Path> s = Files.list(dir)) {
            files = s.filter(p -> p.toString().endsWith(".json")).sorted().toList();
        }
        assertFalse(files.isEmpty());
        return files.stream().map(path -> DynamicTest.dynamicTest(path.getFileName().toString(), () -> {
            Case c = CASES.readValue(path.toFile(), Case.class);
            if (c.skip() != null && c.skip().containsKey("remote")) return;
            Map<String, Integer> flags = new HashMap<>();
            if (c.server() != null) flags.putAll(c.server());
            if (c.limits() != null) flags.putAll(c.limits());
            try (Support.Server server = Support.start(flags)) {
                List<Client> clients = new ArrayList<>();
                run(path.getFileName().toString(), c, (key, n) -> {
                    Client z = Client.builder(server.url).key(server.keys.get(key)).pageSize(n).build();
                    clients.add(z);
                    return z;
                });
                clients.forEach(Client::close);
            }
        }));
    }
}
