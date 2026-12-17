# API reference

tupl's API is four services, defined in `proto/tupl/v1`. Every method is a POST to `/tupl.v1.<Service>/<Method>`, in gRPC, gRPC-Web or the Connect protocol. With Connect, the request and the reply are plain JSON. [The server docs](server.md) cover how to call it, [consistency](server.md#consistency), [API keys](server.md#api-keys), [errors](server.md#errors) and [limits](server.md#limits). This page lists what each method takes and returns.

The examples are Connect JSON: field names are lowerCamelCase, enums are their names as strings, and a field left out has its zero value. Each example sends `Content-Type: application/json` and an `Authorization: Bearer` key.

## Types

| Type | Fields | Notes |
| :-- | :-- | :-- |
| ObjectRef | `type`, `id` | an object, such as `document:readme` |
| SubjectRef | `type`, `id`, `relation` | an object (`user:alice`), every object of a type (`id` `*`), or the holders of a relation on an object (`group:eng#member`) |
| Relationship | `resource` (ObjectRef), `relation`, `subject` (SubjectRef), `expiresAt`, `caveat` (ContextualizedCaveat) | the subject has the relation on the resource, until `expiresAt` when it is set: an RFC 3339 time in JSON, kept to the microsecond; and under `caveat` when it is set. See [expiring relationships](schema.md#expiring-relationships) and [caveats](schema.md#caveats) |
| ContextualizedCaveat | `name`, `context` | a caveat of the schema, and a JSON object of its parameters stored with the relationship. Where a request's context sets the same parameter, this one wins |
| RelationshipFilter | `all`, `resourceType`, `resourceId`, `relation`, `subject` (SubjectFilter) | an empty field matches anything, but a filter must set `all`, `resourceType` or `subject` |
| SubjectFilter | `type`, `id`, `relation`, `nonWildcard` | an empty `id` matches any id, including `*`, and `*` matches only the wildcard. A `relation` left out matches any; `""` matches subjects without one |
| Condition | `filter` (RelationshipFilter), `must` | `must` is `MUST_MATCH` or `MUST_NOT_MATCH` |
| Consistency | one of `minimizeLatency`, `atLeastAsFresh`, `atExactSnapshot`, `fullyConsistent` | see [consistency](server.md#consistency). Left out, it is `minimizeLatency` |

Revision tokens (`checkedAt`, `readAt`, `writtenAt`, `deletedAt`, `revision`) are opaque strings. Pass them back as they are.

## PermissionsService

### Check

Whether a subject has a permission or a relation on an object. Scope `check`, or `read` with `explain`.

| Request | |
| :-- | :-- |
| `consistency` | Consistency |
| `resource` | ObjectRef |
| `permission` | a permission or a relation of the resource's type |
| `subject` | SubjectRef; not a wildcard, but it may be a subject set |
| `explain` | also return why |
| `legacyAllowed` | another system's decision for the same question, to compare with; see [comparing with another system](server.md#comparing-with-another-system). It changes nothing in the reply |
| `context` | a JSON object of [caveats'](schema.md#caveats) parameters, at most 4 KiB as JSON; more is `invalid_argument`. A relationship's stored context wins where both set a parameter |

| Reply | |
| :-- | :-- |
| `result` | `RESULT_HAS_PERMISSION`, `RESULT_NO_PERMISSION`, or `RESULT_CONDITIONAL`: a caveat the context doesn't decide stands in the way |
| `allowed` | true exactly when `result` is `RESULT_HAS_PERMISSION` |
| `missingContext` | for `RESULT_CONDITIONAL`, the parameters the context lacks, sorted |
| `checkedAt` | the revision the check read at |
| `explanation` | with `explain`: a tree of how each path was decided |

Treat anything but `RESULT_HAS_PERMISSION` as a denial, including `RESULT_CONDITIONAL`, a missing field, a value your client doesn't know, and any error.

```
POST /tupl.v1.PermissionsService/Check
{"resource":{"type":"document","id":"readme"},"permission":"view","subject":{"type":"user","id":"alice"}}

{"result":"RESULT_HAS_PERMISSION","allowed":true,"checkedAt":"..."}
```

An explanation node has a `kind`, `allowed`, `conditional` (when it is neither allowed nor denied, as it rests on a caveat the context leaves undecided, or one that failed), the `object` and `relation` it is about, the `expr` it evaluated, a `relationship` for a stored relationship or wildcard, a `note`, its `children`, and `more`, the number of children it leaves out. The kinds are permission, relation, union, intersection, exclusion, arrow, nil, relationship, wildcard, self, cycle and fixpoint. Explanations are cut to a size; see [limits](server.md#limits).

### BulkCheck

Several checks at one revision. Scope `check`. Items the check cache doesn't hold are read ahead together, a hop at a time in one batched read per hop where the datastore batches, so a thousand items cost a few round trips rather than a few for each; each is still answered, and cached, on its own.

| Request | |
| :-- | :-- |
| `consistency` | Consistency |
| `items` | each a `resource`, `permission`, `subject` and optional `legacyAllowed` and `context`, as in Check; at most `max_bulk_check_items` (1000) |

| Reply | |
| :-- | :-- |
| `results` | one per item, in order: `result`, `allowed`, `missingContext`, and `error` (`code`, `message`, `reason`) when that item failed. A failed item is a denial; the others still answer |
| `checkedAt` | the revision every item read at |

```
POST /tupl.v1.PermissionsService/BulkCheck
{"items":[
  {"resource":{"type":"document","id":"readme"},"permission":"view","subject":{"type":"user","id":"alice"}},
  {"resource":{"type":"document","id":"readme"},"permission":"edit","subject":{"type":"user","id":"bob"}}]}

{"results":[{"result":"RESULT_HAS_PERMISSION","allowed":true},{"result":"RESULT_NO_PERMISSION"}],"checkedAt":"..."}
```

### Expand

The tree of who has a relation or permission on one object. Scope `read`.

| Request | |
| :-- | :-- |
| `consistency` | Consistency |
| `resource` | ObjectRef |
| `relation` | a relation or a permission |

The reply's `tree` is a PermissionTree, and `readAt` the revision. A relation is a leaf holding its stored `subjects`, including subject sets, which aren't expanded further. A permission has one child, its expression; an operator (union, intersection, exclusion) has its operands; an arrow has one child for each object it reaches. A node also has its `kind`, `object`, `relation` and `expr`. An expansion of more than 100,000 nodes fails with `resource_exhausted`.

### LookupResources

The ids of the objects of a type on which a subject has a permission, in pages. Scope `read`.

| Request | |
| :-- | :-- |
| `consistency` | Consistency; later pages read at the first page's revision, whatever this says |
| `resourceType`, `permission` | what to look for |
| `subject` | SubjectRef |
| `limit` | the page size, at most `max_page_size` (1000); 0 asks for that maximum |
| `cursor` | the previous page's `nextCursor`, with the request otherwise the same |
| `context` | caveats' parameters, as in Check. Only what is allowed comes back, not what a caveat leaves conditional |

| Reply | |
| :-- | :-- |
| `resourceIds` | in id order |
| `nextCursor` | empty on the last page |
| `readAt` | the revision |

A page comes back empty only at the end. See [lookups](server.md#lookups) for how candidates are found, and what a lookup costs.

```
POST /tupl.v1.PermissionsService/LookupResources
{"resourceType":"document","permission":"view","subject":{"type":"user","id":"alice"},"limit":100}

{"resourceIds":["readme","roadmap"],"readAt":"..."}
```

### LookupSubjects

The ids of the subjects of a type that have a permission on an object, in pages. Scope `read`.

| Request | |
| :-- | :-- |
| `consistency`, `limit`, `cursor`, `context` | as in LookupResources |
| `resource` | ObjectRef |
| `permission` | a permission or a relation |
| `subjectType` | the type of subject to list |

The reply has `subjectIds`, `nextCursor` and `readAt`, and `everyoneElse`. The ids are only of subjects the store mentions. A subject it never mentions, such as a user created later, gets the answer `everyoneElse` gives, which is true when a wildcard grants the permission.

## RelationshipsService

### WriteRelationships

An atomic write: every update and condition holds, or nothing is written. Scope `write`.

| Request | |
| :-- | :-- |
| `updates` | each an `op` and a `relationship`. `OP_TOUCH` creates it or leaves it in place; `OP_CREATE` creates it and fails with `already_exists` if it is there; `OP_DELETE` removes it if it is there |
| `preconditions` | Conditions checked against the state before the write |
| `postconditions` | Conditions checked against the state the write produces, for invariants such as "a document keeps an owner" |

An expired relationship counts as absent: `OP_CREATE` succeeds over it, and conditions don't see it. `OP_TOUCH` with a different `expiresAt`, or none, replaces the stored one. A relationship whose `expiresAt` has already passed is refused with `invalid_argument`.

The reply's `writtenAt` is the revision written. Use it as `atLeastAsFresh` to read your own write. A failed condition is `failed_precondition`, reason `precondition`. Updates and conditions together are limited to `max_write_updates` (1000). Every relationship must be allowed by the schema.

```
POST /tupl.v1.RelationshipsService/WriteRelationships
{"updates":[{"op":"OP_TOUCH","relationship":{"resource":{"type":"document","id":"readme"},"relation":"viewer","subject":{"type":"user","id":"bob"}}}],
 "preconditions":[{"filter":{"resourceType":"document","resourceId":"readme","relation":"owner"},"must":"MUST_MATCH"}]}

{"writtenAt":"..."}
```

### DeleteRelationships

Deletes the relationships that match a filter. Scope `admin`.

| Request | |
| :-- | :-- |
| `filter` | RelationshipFilter |
| `limit` | with more matches than this, nothing is deleted, with `failed_precondition`, reason `too_many`. 0 means no limit |
| `allowPartial` | with more matches than `limit`, delete the first `limit`, in key order, and report `more` |
| `dryRun` | report the count, and the same errors, without deleting |
| `preconditions`, `postconditions` | as in WriteRelationships |

The reply has `deletedAt`, the `count` deleted, and `more`.

### ReadRelationships

The stored relationships that match a filter, in pages. Scope `read`.

| Request | |
| :-- | :-- |
| `consistency`, `limit`, `cursor` | as in LookupResources |
| `filter` | RelationshipFilter |

The reply has `relationships`, `nextCursor` and `readAt`. Relationships that have expired are left out, and the rest carry their `expiresAt`.

### ImportRelationships

One batch of an import: every relationship is touched, so a batch sent twice ends in the same state. Scope `admin`. The request is `relationships`, at most `max_import_batch` (10,000). The reply is `writtenAt` and the `count` written. `tupl rel import` sends batches of 1,000 and can check an import before writing it: see [importing and backfilling](migration.md#importing-and-backfilling).

### ExportRelationships

Every stored relationship at one revision, as a stream, leaving out those that have expired. Scope `read`. The request is a `consistency`. Each message has up to `max_page_size` `relationships`, in key order, with their `expiresAt`, and the same `readAt`.

## SchemaService

### ReadSchema

Scope `read`. Takes a `consistency`; returns the `schema` text and `readAt`.

### WriteSchema

Scope `admin`.

| Request | |
| :-- | :-- |
| `schema` | the schema text, at most `max_schema_bytes` (1 MiB) |
| `force` | write even if stored relationships would be orphaned |
| `dryRun` | report what the write would do, without writing |

| Reply | |
| :-- | :-- |
| `writtenAt` | empty for a dry run |
| `warnings` | the type checker's warnings |
| `orphans` | each kind of stored relationship the change strands: a `reason`, a `filter` that selects them, their `count`, and a `sample`. The `filter` is left out when no filter can select them alone: when they differ from relationships the change leaves allowed only in their expiration or caveat, such as `user with on_network` dropped while `user` stays |

A schema with errors is `invalid_argument`. A change that would orphan relationships, without `force`, is `failed_precondition`, reason `orphans`, and writes nothing.

### ValidateSchema

Scope `read`. Takes a `schema`; returns its `errors` and `warnings`, each a `line`, `column` and `message`. It writes nothing.

### DiffSchema

Scope `read`. Takes a `schema`; returns the `changes` from the stored schema, in plain words such as "relation document#banned removed", and the `orphans` writing it would make.

## WatchService

### Watch

Streams every change after a revision. Scope `read`.

The request is `after`, a revision token; left out, it is the head. Each message is one revision: its `revision` token, the relationships `created` and `deleted`, and `schema` when that revision wrote one. The stream ends with an error when the server can't go on, for example when `after` is older than the store's history. A client that caches anything must then flush it and start again from a fresh read.
