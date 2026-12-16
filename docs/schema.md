# Schema language

A tupl schema defines object types, the relations between them, and the permissions computed from those relations. The language follows SpiceDB's, so many SpiceDB schemas load unchanged. The differences are listed at the end.

```
definition user {}

definition team {
	relation member: user | team#member
}

definition folder {
	relation parent: folder
	relation owner: user
	relation viewer: user | user:* | team#member
	permission view = viewer + owner + parent->view
	permission edit = owner + parent->edit
}

definition document {
	relation parent: folder
	relation owner: user
	relation editor: user | team#member
	relation viewer: user | team#member
	relation banned: user
	permission edit = owner + editor + parent->edit
	permission view = (viewer + edit + parent->view) - banned
}
```

## Definitions

`definition name { ... }` declares an object type. A name may carry prefixes, as in `acme/document`. A definition holds relations and permissions in any order. They share one namespace, so a relation and a permission can't have the same name.

## Relations

`relation viewer: user | user:* | team#member` declares a relation and the subjects it accepts:

| Form | Accepts |
| :-- | :-- |
| `user` | an object of that type, such as `user:alice` |
| `user:*` | the wildcard `user:*`, which stands for every user, including users added later |
| `team#member` | a subject set: whoever has `member` on a team, such as `team:eng#member` |

A subject set may name a relation or a permission of its type. `user#...` is accepted and means `user`.

## Permissions

`permission view = ...` computes a set of subjects:

| Operator | Meaning |
| :-- | :-- |
| `a + b` | union: in `a` or in `b` |
| `a & b` | intersection: in both |
| `a - b` | exclusion: in `a` and not in `b` |
| `rel->perm` | arrow: `perm` on every object that `rel` points to |
| `nil` | nobody |
| `( ... )` | grouping |

Precedence, from tightest to loosest: `->`, then `+`, then `&`, then `-`. Every operator is left-associative. So `viewer + editor - banned` means `(viewer + editor) - banned`, and `a - b + c` means `a - (b + c)`. This is SpiceDB's precedence, but it isn't the order most people expect, so the formatter writes parentheses wherever operators mix, and the type checker warns when a permission mixes them without parentheses.

One permission's expression holds at most 256 terms (relations, arrows and `nil`), and nests parentheses at most 32 deep. Past either, the schema is refused with an error where the limit was crossed. Real schemas come nowhere near them; split a longer expression into permissions that use each other.

## Comments and formatting

`// line` and `/* block */` comments are allowed anywhere whitespace is. `tupl schema fmt` keeps them. A comment inside an expression moves above its relation or permission. The formatter indents with tabs, writes one member per line and one blank line between definitions, and keeps a single blank line between members where you had one or more. Formatting is idempotent, and formatting never changes what a schema means.

## Names

Type, relation and permission names start with a lowercase letter, then lowercase letters, digits and underscores, up to 64 characters. A prefixed type name such as `acme/doc` may be up to 128 characters. These are reserved words: `definition`, `relation`, `permission`, `nil`, `caveat`, `with`, `use`, `import`, `partial`.

## Type checking

`tupl schema validate` and every schema write check that:

- definition names are unique, and member names are unique within a definition;
- every type a relation lists exists, and every subject set `type#rel` names a relation or permission of that type;
- no relation lists the same type twice;
- a permission refers only to members of its own definition;
- the left side of an arrow is a relation, not a permission;
- the left side of an arrow doesn't allow a wildcard, directly or through the subject sets it allows (a relation whose subject sets reach `user:*`);
- the right side of an arrow exists on at least one type the left side allows;
- no permission refers to itself through members of the same object (`permission a = b`, `permission b = a + x`). Cycles through arrows and subject sets are fine and are handled at evaluation time.

All errors are reported at once, each with `line:column`.

These cases are reported as warnings, and `--strict` turns them into failures:

- a permission that mixes operators without parentheses;
- an arrow over a relation that allows subject sets: the arrow goes to the object and ignores the subject relation;
- an arrow whose right side is missing on some of the left side's types: the arrow grants nothing through those types;
- a permission that can depend on itself through the right side of `-`, across objects (`permission effective = member - excluded` with `relation excluded: group#effective`): if relationships form that cycle, Check returns an error (see below).

## Relationships and ids

A relationship is written `type:id#relation@type:id`, or `type:id#relation@type:id#relation` for a subject set. That string is also its key, so writing the same relationship twice is idempotent.

Ids use the characters `A-Z a-z 0-9 _ - . @ + = / | : ~ %` and are 1 to 1024 bytes long. `*` on its own is the wildcard subject and can't be a resource id. Ids are ASCII and case-sensitive: `Alice@example.com` and `alice@example.com` are different users, so normalise them in your app if you need to. To store other characters, percent-encode them.

Parsing splits at the first `:` (type), then the first `#` (resource id), then the first `@` (relation), then the first `:` (subject type) and the first `#` (subject id). Names never contain these characters, and ids never contain `#`. So ids may contain `@` and `:`, such as emails and URNs, with no escaping, and two different relationships never share a key. A subject relation of `...` is accepted and means no relation.

Only relations can be written, not permissions. A written relationship must match a type the relation lists:

- a plain type for an object;
- `type:*` for the wildcard;
- `type#rel` for a subject set.

The conditions on a write (`Require`, `Forbid`, `Ensure`, `EnsureNone`) may name only types, relations and subject relations the schema has, so a misspelled condition is an error instead of a condition that never matches. Reads and deletes by filter aren't checked against the schema, so relationships stranded by a forced schema change can still be found and removed.

## Evaluation

- Subjects are typed everywhere. `service:alice` never matches `user:alice`.
- A wildcard matches every subject of its type that has no relation. `user:*` matches `user:alice`, and `team:*` doesn't match `team:eng#member`.
- Check reads only stored relationships that the current schema allows. A `user:*` relationship under a relation that doesn't list `user:*` grants nothing, however it got into the store. The same goes for relationships stranded by a forced schema change.
- The subject of a check may be a subject set (`team:eng#member`), but not a wildcard. A subject set has every relation it names: `team:eng#member` has `member` on `team:eng`.
- Check accepts relations as well as permissions.
- An arrow over a subject set, `relation parent: group#member` with `parent->view`, evaluates `view` on the group and ignores `#member`.
- Cycles in the data, such as folders that are each other's parents or groups that include each other, are allowed. A cycle never grants access by itself: each answer is the least fixpoint, the smallest set of grants the relationships support.
- With exclusion, an answer can be undefined, for example a group whose effective members are its members minus its own effective members. Precisely, each answer is the relation's value in the well-founded model of the schema and relationships. The answer doesn't depend on evaluation order: `a + (b - c)` with `a` true is allowed even if `b - c` is undefined. When the answer is undefined, Check returns an error saying so, never a guess. A cycle wholly inside the subtracted side, such as nested groups under `banned`, is ordinary data and evaluates normally.
- A check fails with an error, not a denial, when it goes deeper than 50 relations or visits more than 100,000 (object, relation) pairs. Both limits are configurable.
- If the datastore fails, Check returns the error. It never answers "allowed".
- Explain returns the path that granted access: one granting branch of each union and every branch of an intersection. For a denial it shows where each path stopped; a denied intersection lists the terms it had before the one it lacked. Operands are visited in schema order and relationships in key order, so the output doesn't depend on write order. Expand returns the full tree of a relation or permission.

## Changing a schema

A schema write is refused if it would strand stored relationships:

- a removed type, used as a resource or as a subject;
- a removed relation, or a relation that became a permission;
- a removed member still used in subject sets (`team#member`);
- a subject type, wildcard or subject set that a relation no longer lists, including a subject set changed from `team#member` to `team#admin`.

The error lists each kind with a count and a few examples. With Force the schema is written anyway and the result lists the same. The stranded relationships stay stored and grant nothing. DryRun reports what a write would do without writing.

## Expiring relationships

A relationship can stop counting at a set time: a trial, a contractor's access, a temporary ban. Allow it in the schema with `use expiration` at the top and `with expiration` on the subject types that may expire:

```
use expiration

definition user {}

definition document {
	relation viewer: user | user with expiration
	relation banned: user with expiration
	permission view = viewer - banned
}
```

Then write the relationship with its expiration, an RFC 3339 time:

```
document:readme#viewer@user:alice[expiration:2026-12-31T00:00:00Z]
```

- **Strict types.** `user with expiration` accepts only relationships that expire, and `user` only those that don't. List both to accept both. A schema change that drops `with expiration` strands the expiring relationships, as any change of allowed types does. This follows SpiceDB's code, which keeps the trait as the relation's `required_expiration`, although its documentation doesn't say so.
- **One expiration per relationship.** It isn't part of the key: touching a relationship with another expiration, or none, replaces it.
- **Expired means absent everywhere.** From its expiration on, a relationship doesn't count in checks, lookups or Expand. Reads and exports leave it out, and write conditions don't see it. Create succeeds over it, where SpiceDB returns an error until it is cleaned up.
- **A write refuses an expiration that has already passed**, so an import of old data fails loudly instead of disappearing.
- **The time is the server's.** Each request is judged at one moment, taken when it arrives. That includes a read at an older revision: its relationships expire by the current time, not by the revision's.
- **To the microsecond.** Expirations are kept in microseconds, in UTC.
- **Storage.** An expired relationship stays stored until the server's [expiry sweep](operations.md#the-expiry-sweep) deletes it, 30 seconds after its expiration by default.

A check's result is cached only until the earliest expiration it read, including one on the subtracted side of an exclusion, such as a ban: once the ban ends, so does the cached denial.

## Caveats

A caveat is a condition a relationship holds under, decided at check time from the request: an office network, business hours, a trial's quota. Declare it with typed parameters and a [CEL](https://cel.dev) expression, then allow it on a subject type with `with`:

```zed
caveat on_network(user_ip ipaddress, allowed_cidr string) {
	user_ip.in_cidr(allowed_cidr)
}

definition user {}

definition document {
	relation owner: user
	relation viewer: user | user with on_network
	permission view = owner + viewer
}
```

Write the relationship with the caveat's name, and optionally a JSON object of parameters stored with it:

```
document:plan#viewer@user:cy[on_network:{"allowed_cidr":"10.0.0.0/8"}]
```

A check gives the rest as its context: `tupl check document:plan view user:cy --context '{"user_ip": "10.1.2.3"}'`, `CheckRequest.With(...)` in Go, `context` in the API. The answer is one of three:

- **allowed**, when the caveat holds;
- **denied**, when it doesn't;
- **conditional**, when the context lacks a parameter the caveat needs. The answer names them (`missing_context`), and isn't an allow: SDKs' plain checks return false for it, and their decide calls tell it apart.

How they combine:

- **The stored context wins.** Where a relationship stores a parameter and the request gives it too, the stored value counts, so a request can't widen what was written.
- **Strong three-valued logic.** A union with one branch allowed is allowed, and an intersection with one part denied is denied, whatever the conditional parts would say. Otherwise a conditional part makes the whole conditional; an exclusion whose subtracted side is conditional is conditional.
- **A caveat that fails to evaluate**, such as a division by zero, is unknown like a conditional one, and combines the same way, so an allowed branch elsewhere still allows. An answer that rests on it is an error, never an allow. Of two failures, the one reported doesn't depend on the order they were met in.
- **Lookups list only what is allowed**, never what is conditional.
- **Strict types**, as with expirations: `user with on_network` accepts only relationships under that caveat, and `user` only those under none. `with on_network and expiration` takes both.
- **A context is shared**: one request's context serves every caveat the check meets, so a parameter one caveat doesn't have is ignored, not an error. A stored context, though, must fit its caveat: a name it doesn't have, or a value of the wrong type, is refused at write.
- **Not cached.** A check that read a caveated relationship isn't kept in the server's check cache, since another context could answer differently. One that read none is cached as before, whatever its context.

Parameter types: `int`, `uint`, `double`, `bool`, `string`, `bytes` (base64), `duration` (`"1h30m"`), `timestamp` (RFC 3339), `ipaddress` (a string, with `in_cidr`), `list<T>`, `map<T>` (string keys) and `any`. The expression must return a bool. Limits: an expression of at most 4 KiB, 1000 nodes and 32 levels of nesting, a cost of at most 100,000 per evaluation, and a context of at most 4 KiB as JSON, stored or sent. A context sent through the API carries numbers as doubles, so an integer past 2^53 can't come through exactly; send it as a string.

A schema change that changes a caveat's parameters is refused when a stored context no longer fits them, as any change that strands relationships is.

The browser playground's engine leaves CEL out, to stay small; a schema with a caveat loads the engine with CEL, about four times the size, when it is first needed.

## Validation files

`tupl validate file.yaml` runs a SpiceDB-style validation file:

```yaml
schema: |-
  definition user {}
  definition document {
    relation viewer: user
    permission view = viewer
  }
relationships: |-
  // comments and blank lines are allowed
  document:readme#viewer@user:alice
assertions:
  assertTrue:
    - document:readme#view@user:alice
  assertFalse:
    - document:readme#view@user:bob
```

`schemaFile: path` may replace `schema`. Errors point at lines of the YAML file. A failed assertion prints its explanation. The command exits non-zero on any failure.

With [caveats](#caveats), an assertion may end in ` with {...}`, the check's context as a JSON object, and `assertCaveated` lists checks that must come out conditional:

```yaml
assertions:
  assertTrue:
    - 'document:plan#view@user:cy with {"user_ip": "10.1.2.3"}'
  assertFalse:
    - 'document:plan#view@user:cy with {"user_ip": "172.16.0.1"}'
  assertCaveated:
    - document:plan#view@user:cy
```

In the `validation` section, a subject that has the permission only under a caveat the checks leave undecided is marked `[...]`, as in SpiceDB: `[user:cy[...]] is <document:plan#viewer>`.

`now: 2026-06-05T00:00:00Z` sets the moment the assertions and expected relations judge [expirations](#expiring-relationships) at, so a file answers the same whenever it runs; without it, they judge at the time it runs. The relationships load as written, so an expiration long past is fine in a file.

The `validation` section lists, for a resource and permission, every subject expected to have it, and the stored relations through which each one does:

```yaml
validation:
  document:readme#view:
    - "[team:all#member] is <document:readme#viewer>"
    - "[team:eng#member] is <team:all#member>"
    - "[user:alice] is <team:eng#member>"
  document:public#view:
    - "[user:* - {user:mallory}] is <document:public#viewer>"
```

tupl walks the expansion of the permission, expanding every subject set it meets, and collects each subject named by a stored relation along the way: users, other objects, subject sets and wildcards. It keeps the ones a check allows, each with the relations that named it. A wildcard is kept when it grants the permission, with the known subjects that still lack it, here a banned user, listed after ` - `. The list in the file must match exactly: the same subjects, each through the same relations. Order doesn't matter.

## Not supported yet

Each of these gives a "not supported yet" error, not a generic parse failure:

- arrow functions (`.any()`, `.all()`);
- nested arrows (`a->b->c`);
- composable schemas (`import`, `partial`).

## Differences from SpiceDB

"Verified" means checked against SpiceDB's documentation or source (authzed.com/docs/spicedb/concepts/schema, pkg/schemadsl/parser). "Unverified" means it is believed but not confirmed; treat those rows as claims to check.

| Topic | tupl | SpiceDB | Status |
| :-- | :-- | :-- | :-- |
| Operator precedence | `->`, `+`, `&`, `-`, left-associative | the same | verified |
| Mixed operators | warning; fmt adds parentheses | silent | verified (precedence) |
| Name length | 1 to 64 characters | 3 to 64 | verified |
| Nested arrows | "not supported yet" error | "nested arrows not yet supported" error | verified |
| Wildcard on an arrow's left side, direct or through subject sets | error | error | verified |
| Subject set on an arrow's left side | accepted, with a warning; the relation is ignored | accepted; the relation is ignored | verified |
| Arrow's right side missing on every type | error | accepted | unverified |
| Arrow's right side missing on some types | warning | accepted silently; the arrow yields nothing through those types | verified |
| Permission referring to itself on the same object | error | unverified | unverified |
| Cycles in the data | least fixpoint; an error only when the answer is undefined | no cycle detection: a cycle runs to the depth limit and fails | verified |
| Check on a wildcard subject | error | error ("cannot perform check on wildcard subject") | verified |
| Same relationship twice in one write, under any operations | error | error | verified |
| Delete of a missing relationship | no-op | no-op | unverified |
| Create of an existing relationship | error | error (AlreadyExists) | unverified |
| `with expiration` | the type accepts only expiring relationships; list the plain type too to accept both | the same, as the code reads (`required_expiration` on the allowed relation) | unverified: the code, not the docs |
| `with caveat` | the type accepts only relationships under that caveat; list the plain type too to accept both | the same | unverified |
| Caveat context: stored and request both set a parameter | the stored value wins | the same | unverified |
| Combining conditional answers | strong three-valued logic per operator | builds a caveat expression and evaluates it whole, so `a - a` can come out denied where tupl says conditional | unverified |
| A caveat that fails to evaluate | unknown: an allowed branch elsewhere still allows; an answer resting on it is an error | an error for the request | unverified |
| Request context with a parameter the caveat lacks | ignored | ignored | unverified |
| Lookups and conditional answers | left out | returned, marked conditional | unverified |
| Caveat parameter types | the scalar types above, `list<T>`, `map<T>`, `any`, `ipaddress` | the same set | unverified |
| Create over an expired relationship not yet cleaned up | succeeds, replacing it | error | verified (docs) |
| A write with an expiration in the past | refused | unverified | unverified |
| Whose clock expires relationships | the tupl server's, once per request | the datastore's | verified (docs) |
| Ids | adds `@ . : ~ %` to SpiceDB's set | `[a-zA-Z0-9/_\|\-=+]` | unverified |
| Relationships the schema doesn't allow | ignored by Check | refused at write; unverified whether stored ones are read | unverified |
| Schema change that strands relationships | refused unless forced; force keeps them stored and inert | refused, with no force option | unverified |
| Postconditions | checked against the state the write produces | only preconditions | unverified |
| Size of one expression | at most 256 terms and 32 levels of parentheses | no limit known | unverified |
| `user#...` in a relation's types | accepted, means `user` | accepted | unverified |
| Expected relations: entry syntax `[subject] is <object#relation>/...`, `[...]` caveat marker, ` - {...}` wildcard exclusions | the same | the same | verified (pkg/validationfile/blocks/expectedrelations.go) |
| Expected relations: comparison (exact set of subjects, subject sets listed with their members, the relations each was found through) | as described above | not found in the docs or the parsing code | unverified |
