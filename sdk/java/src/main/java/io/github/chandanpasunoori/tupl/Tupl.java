package io.github.chandanpasunoori.tupl;

import java.time.Instant;
import java.util.Collections;
import java.util.List;
import java.util.Map;

/**
 * The values the client takes and returns, and their builders.
 *
 * <pre>{@code
 * import static io.github.chandanpasunoori.tupl.Tupl.*;
 *
 * var z = Client.create("http://localhost:8080", System.getenv("TUPL_KEY"));
 * String tok = z.grant(user("alice").as("editor").on("document", "readme"));
 * boolean ok = z.using(atLeast(tok)).check(user("alice").can("edit").on("document", "readme"));
 * }</pre>
 */
public final class Tupl {
    private Tupl() {}

    static String need(String v, String what) {
        if (v == null) {
            throw TuplException.invalid(what + " is null");
        }
        return v;
    }

    static <T> T need(T v, String what) {
        if (v == null) {
            throw TuplException.invalid(what + " is null");
        }
        return v;
    }

    /** An object: {@code document:readme}. */
    public record ObjectRef(String type, String id) {
        public ObjectRef {
            need(type, "an object's type");
            need(id, "an object's id");
        }

        @Override
        public String toString() {
            return type + ":" + id;
        }
    }

    /**
     * A subject: an object, every object of a type (id {@code *}), or a subject set (with a relation, {@code
     * team:eng#member}). It builds checks, relationships and lookups.
     */
    public record Subject(String type, String id, String relation) {
        public Subject {
            need(type, "a subject's type");
            need(id, "a subject's id");
            relation = relation == null ? "" : relation;
        }

        /** The subject set of the holders of {@code relation} on this object. */
        public Subject rel(String relation) {
            return new Subject(type, id, relation);
        }

        /** Starts a check or a lookup: {@code user("alice").can("edit").on("document", "readme")}. */
        public Asking can(String permission) {
            return new Asking(this, permission);
        }

        /** Starts a relationship: {@code user("alice").as("editor").on("document", "readme")}. */
        public Granting as(String relation) {
            return new Granting(this, relation);
        }

        @Override
        public String toString() {
            return type + ":" + id + (relation.isEmpty() ? "" : "#" + relation);
        }
    }

    /**
     * A caveat of the schema, by name, and the context stored with it: a JSON object of some of its parameters, empty
     * for none. A check's context gives the rest; where both set a parameter, the stored one wins.
     *
     * <p>The context is taken as JSON takes it (strings, booleans, numbers, nulls, lists, maps, and anything Jackson
     * writes as one of those) and kept as plain values, unmodifiable, its keys sorted at every level. The API carries
     * numbers as doubles, so an integer past 2^53 can't come back exactly. A value JSON can't hold is
     * {@code invalid_argument}.
     */
    public record Caveat(String name, Map<String, Object> context) {
        public Caveat {
            need(name, "a caveat's name");
            // An empty name on the wire is no caveat: refused, rather than a relationship written without its condition.
            if (name.isEmpty()) {
                throw TuplException.invalid("a caveat's name is empty");
            }
            context = Wire.context(context, "caveat " + name + "'s context");
        }

        /** A caveat with no stored context. */
        public Caveat(String name) {
            this(name, null);
        }

        /** {@code on_net}, or {@code on_net:{"cidr":"10.0.0.0/8"}} with a context: compact JSON, its keys sorted. */
        @Override
        public String toString() {
            return context.isEmpty() ? name : name + ":" + Wire.compact(context);
        }
    }

    /**
     * The subject has the relation on the resource, until {@code expiresAt} when it is not null, and only where
     * {@code caveat} holds when it is not null. The server keeps an expiration to the microsecond: a write refuses one
     * with nanoseconds, one at or before 1970, and one past the year 9999, rather than round it.
     */
    public record Relationship(ObjectRef resource, String relation, Subject subject, Instant expiresAt, Caveat caveat) {
        public Relationship {
            need(resource, "a relationship's resource");
            need(relation, "a relationship's relation");
            need(subject, "a relationship's subject");
        }

        /** A relationship that doesn't expire. */
        public Relationship(ObjectRef resource, String relation, Subject subject) {
            this(resource, relation, subject, null, null);
        }

        /** A relationship without a caveat, expiring at {@code expiresAt} when it is not null. */
        public Relationship(ObjectRef resource, String relation, Subject subject, Instant expiresAt) {
            this(resource, relation, subject, expiresAt, null);
        }

        /** The relationship, expiring at {@code t}: {@code user("alice").as("viewer").on("document", "readme").until(t)}. */
        public Relationship until(Instant t) {
            return new Relationship(resource, relation, subject, need(t, "an expiration"), caveat);
        }

        /** The relationship under caveat {@code name}, with no stored context. */
        public Relationship caveated(String name) {
            return new Relationship(resource, relation, subject, expiresAt, new Caveat(name));
        }

        /**
         * The relationship under caveat {@code name}, with {@code context} stored with it:
         * {@code user("alice").as("viewer").on("document", "readme").caveated("on_net", Map.of("cidr", "10.0.0.0/8"))}.
         */
        public Relationship caveated(String name, Map<String, ?> context) {
            return new Relationship(resource, relation, subject, expiresAt, new Caveat(name, Collections.unmodifiableMap(need(context, "a caveat's context"))));
        }

        /**
         * The canonical form, {@code document:readme#viewer@user:alice}, ending in {@code [on_net]} or
         * {@code [on_net:{"cidr":"10.0.0.0/8"}]} under a caveat, then in {@code [expiration:2026-12-31T00:00:00Z]} when it
         * expires.
         */
        @Override
        public String toString() {
            String s = resource + "#" + relation + "@" + subject;
            if (caveat != null) {
                s += "[" + caveat + "]";
            }
            return expiresAt == null ? s : s + "[expiration:" + Wire.time(expiresAt) + "]";
        }
    }

    /**
     * A check. {@code legacyAllowed} is another system's decision for the same question, or null to send none.
     * {@code context} gives caveats' parameters, at most 4 KiB as JSON; empty sends none. Where a relationship stores a
     * value for the same parameter, the stored one wins.
     */
    public record CheckRequest(ObjectRef resource, String permission, Subject subject, Boolean legacyAllowed, Map<String, Object> context) {
        public CheckRequest {
            need(resource, "a check's resource");
            need(permission, "a check's permission");
            need(subject, "a check's subject");
            context = Wire.context(context, "a check's context");
        }

        public CheckRequest(ObjectRef resource, String permission, Subject subject) {
            this(resource, permission, subject, null, null);
        }

        public CheckRequest(ObjectRef resource, String permission, Subject subject, Boolean legacyAllowed) {
            this(resource, permission, subject, legacyAllowed, null);
        }

        /**
         * The check, carrying another system's decision for the same question, such as the system tupl replaces. The
         * answer doesn't change: the server compares the two, counts the outcome and logs a disagreement.
         */
        public CheckRequest comparedWith(boolean allowed) {
            return new CheckRequest(resource, permission, subject, allowed, context);
        }

        /**
         * The check with caveats' parameters:
         * {@code user("alice").can("view").on("document", "readme").with(Map.of("user_ip", ip))}.
         */
        public CheckRequest with(Map<String, ?> context) {
            return new CheckRequest(resource, permission, subject, legacyAllowed, Collections.unmodifiableMap(need(context, "a check's context")));
        }
    }

    /**
     * A lookup of resources. {@code context} gives caveats' parameters, as in a check; empty sends none. A lookup returns
     * only what is allowed, not what a caveat leaves conditional.
     */
    public record LookupRequest(String resourceType, String permission, Subject subject, Map<String, Object> context) {
        public LookupRequest {
            need(resourceType, "a lookup's resource type");
            need(permission, "a lookup's permission");
            need(subject, "a lookup's subject");
            context = Wire.context(context, "a lookup's context");
        }

        public LookupRequest(String resourceType, String permission, Subject subject) {
            this(resourceType, permission, subject, null);
        }

        /** The lookup with caveats' parameters. */
        public LookupRequest with(Map<String, ?> context) {
            return new LookupRequest(resourceType, permission, subject, Collections.unmodifiableMap(need(context, "a lookup's context")));
        }
    }

    /** A lookup of subjects. {@code context} gives caveats' parameters, as in a lookup of resources. */
    public record SubjectsRequest(ObjectRef resource, String permission, String subjectType, Map<String, Object> context) {
        public SubjectsRequest {
            need(resource, "a subject lookup's resource");
            need(permission, "a subject lookup's permission");
            need(subjectType, "a subject lookup's subject type");
            context = Wire.context(context, "a subject lookup's context");
        }

        public SubjectsRequest(ObjectRef resource, String permission, String subjectType) {
            this(resource, permission, subjectType, null);
        }

        /** The subject lookup with caveats' parameters. */
        public SubjectsRequest with(Map<String, ?> context) {
            return new SubjectsRequest(resource, permission, subjectType, Collections.unmodifiableMap(need(context, "a subject lookup's context")));
        }
    }

    /** A check's result: allowed, denied, or conditional on caveat parameters the request's context didn't give. */
    public enum Result {
        ALLOWED,
        DENIED,
        CONDITIONAL
    }

    /** A check's answer, and for {@link Result#CONDITIONAL} the caveat parameters its context lacks, sorted; else none. */
    public record Decision(Result result, List<String> missing) {
        public Decision {
            need(result, "a decision's result");
            missing = missing == null ? List.of() : List.copyOf(missing);
        }
    }

    /** A check or a lookup without its resource. */
    public record Asking(Subject subject, String permission) {
        public CheckRequest on(String type, String id) {
            return new CheckRequest(new ObjectRef(type, id), permission, subject);
        }

        /** Every resource of a type the subject has the permission on. */
        public LookupRequest all(String resourceType) {
            return new LookupRequest(resourceType, permission, subject);
        }
    }

    /** A relationship without its resource. */
    public record Granting(Subject subject, String relation) {
        public Relationship on(String type, String id) {
            return new Relationship(new ObjectRef(type, id), relation, subject);
        }
    }

    public record SubjectsOf(String subjectType) {
        public SubjectsAsking can(String permission) {
            return new SubjectsAsking(subjectType, permission);
        }
    }

    public record SubjectsAsking(String subjectType, String permission) {
        public SubjectsRequest on(String type, String id) {
            return new SubjectsRequest(new ObjectRef(type, id), permission, subjectType);
        }
    }

    /** The subject {@code user:id}. */
    public static Subject user(String id) {
        return new Subject("user", id, "");
    }

    /** The subject {@code type:id}. */
    public static Subject object(String type, String id) {
        return new Subject(type, id, "");
    }

    /** {@code type:*}, every subject of a type. It can be granted where the schema allows it, and can't be checked. */
    public static Subject everyone(String type) {
        return new Subject(type, "*", "");
    }

    /** Starts a subject lookup: {@code subjects("user").can("view").on("document", "readme")}. */
    public static SubjectsOf subjects(String type) {
        return new SubjectsOf(type);
    }

    /**
     * The subject part of a filter. A null {@code relation} matches any; {@code ""} matches only plain subjects, never
     * subject sets.
     */
    public record SubjectFilter(String type, String id, String relation, boolean nonWildcard) {
        public SubjectFilter {
            need(type, "a filter's subject type");
            id = id == null ? "" : id;
        }
    }

    /** Selects relationships; empty fields match anything. */
    public record Filter(String resourceType, String resourceId, String relation, SubjectFilter subject) {
        public Filter {
            resourceType = resourceType == null ? "" : resourceType;
            resourceId = resourceId == null ? "" : resourceId;
            relation = relation == null ? "" : relation;
        }
    }

    /** A filter on a resource type, id and relation; empty parts match anything. */
    public static Filter match(String resourceType, String resourceId, String relation) {
        return new Filter(resourceType, resourceId, relation, null);
    }

    /** One part of an atomic write: an update or a condition. */
    public sealed interface WriteOp permits Touch, Create, Delete, Require, Forbid, Ensure, EnsureNone {}

    /** Writes relationships, leaving existing ones in place. */
    public record Touch(List<Relationship> relationships) implements WriteOp {
        public Touch {
            relationships = copy(relationships, "touch's relationships");
        }
    }

    private static List<Relationship> copy(List<Relationship> rels, String what) {
        need(rels, what);
        rels.forEach(r -> need(r, "a relationship in " + what));
        return List.copyOf(rels);
    }

    /** Writes relationships and fails if any exists. */
    public record Create(List<Relationship> relationships) implements WriteOp {
        public Create {
            relationships = copy(relationships, "create's relationships");
        }
    }

    /** Removes relationships; missing ones are ignored. */
    public record Delete(List<Relationship> relationships) implements WriteOp {
        public Delete {
            relationships = copy(relationships, "delete's relationships");
        }
    }

    /** The write fails unless the filter matches before it. */
    public record Require(Filter filter) implements WriteOp {
        public Require {
            need(filter, "require's filter");
        }
    }

    /** The write fails if the filter matches before it. */
    public record Forbid(Filter filter) implements WriteOp {
        public Forbid {
            need(filter, "forbid's filter");
        }
    }

    /** The write fails unless the filter matches after it, as in "the account still has an owner". */
    public record Ensure(Filter filter) implements WriteOp {
        public Ensure {
            need(filter, "ensure's filter");
        }
    }

    /** The write fails if the filter matches after it. */
    public record EnsureNone(Filter filter) implements WriteOp {
        public EnsureNone {
            need(filter, "ensureNone's filter");
        }
    }

    // Nulls, the array or an element, are invalid_argument, not the
    // NullPointerException List.of would throw.
    private static List<Relationship> rels(Relationship[] rels, String what) {
        need(rels, what);
        for (Relationship r : rels) {
            need(r, "a relationship in " + what);
        }
        return List.of(rels);
    }

    public static WriteOp touch(Relationship... rels) {
        return new Touch(rels(rels, "touch's relationships"));
    }

    public static WriteOp create(Relationship... rels) {
        return new Create(rels(rels, "create's relationships"));
    }

    public static WriteOp delete(Relationship... rels) {
        return new Delete(rels(rels, "delete's relationships"));
    }

    public static WriteOp require(Filter f) {
        return new Require(f);
    }

    public static WriteOp forbid(Filter f) {
        return new Forbid(f);
    }

    public static WriteOp ensure(Filter f) {
        return new Ensure(f);
    }

    public static WriteOp ensureNone(Filter f) {
        return new EnsureNone(f);
    }

    /** How fresh a read must be. */
    public sealed interface Consistency permits Latest, AtLeast, Exact, Full {}

    /** A recent revision, at most the server's max staleness old. The default. */
    public record Latest() implements Consistency {}

    /** At least as fresh as the token, so a read after a write sees it. */
    public record AtLeast(String token) implements Consistency {
        public AtLeast {
            need(token, "atLeast's token");
        }
    }

    /** Exactly the token's revision. */
    public record Exact(String token) implements Consistency {
        public Exact {
            need(token, "exact's token");
        }
    }

    /** The head. */
    public record Full() implements Consistency {}

    public static Consistency latest() {
        return new Latest();
    }

    public static Consistency atLeast(String token) {
        return new AtLeast(token);
    }

    public static Consistency exact(String token) {
        return new Exact(token);
    }

    public static Consistency full() {
        return new Full();
    }

    /**
     * Why a check was decided. {@code conditional}, on a node that isn't allowed, means it is neither allowed nor
     * denied: it rests on a caveat the context leaves undecided, or one that failed; the note says which.
     */
    public record Explanation(
            String kind,
            boolean allowed,
            ObjectRef object,
            String relation,
            String expr,
            String relationship,
            String note,
            List<Explanation> children,
            int more,
            boolean conditional) {
        /** A node that isn't conditional. */
        public Explanation(String kind, boolean allowed, ObjectRef object, String relation, String expr, String relationship, String note,
                List<Explanation> children, int more) {
            this(kind, allowed, object, relation, expr, relationship, note, children, more, false);
        }
    }

    /** A check's answer, and why. */
    public record Explained(boolean allowed, Explanation explanation) {}

    /** The expansion of a relation or permission. */
    public record Tree(String kind, ObjectRef object, String relation, String expr, List<Subject> subjects, List<Tree> children) {}

    public record Orphans(String reason, Filter filter, int count, List<Relationship> sample) {}

    /** A schema write: the new schema's token (empty for a dry run), its warnings, and what it orphans. */
    public record SchemaResult(String token, List<String> warnings, List<Orphans> orphans) {}

    /** A schema read: its text, and the token it was read at. */
    public record SchemaRead(String schema, String token) {}

    /** How a schema is written: force writes it even if it orphans stored relationships; dryRun only reports. */
    public record SchemaOptions(boolean force, boolean dryRun) {
        public static final SchemaOptions NONE = new SchemaOptions(false, false);
    }
}
