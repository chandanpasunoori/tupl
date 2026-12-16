# Concepts

tupl answers one question, many times a second: may this subject do this to this object? It decides from **relationships** your application stores, such as "alice is an editor of the readme" and "the readme is in the design folder", and from a **schema** that says how relationships add up to permissions. Your code asks the question instead of computing roles itself, so every service gets the same answer, and you can ask why.

This is the model of Google's Zanzibar paper, which SpiceDB and OpenFGA also follow.

## Objects, subjects and relationships

An **object** is a type and an id: `document:readme`, `folder:design`, `user:alice`. tupl doesn't store objects. They exist as far as relationships mention them, so creating a user in your application needs nothing in tupl.

A **relationship** says that a subject has a relation on an object:

```
document:readme#editor@user:alice        alice is an editor of the readme
document:readme#parent@folder:design     the readme's parent is the design folder
folder:design#viewer@team:eng#member     the members of team eng view the design folder
folder:design#viewer@user:*              every user views the design folder
```

The **subject** is usually an object. It can also be a **subject set**, the holders of a relation on an object, as in `team:eng#member`. Or it can be a **wildcard**, every object of a type (`user:*`), including users your application adds later. A relationship is also its own key: writing it twice changes nothing.

## The schema

The schema declares each object type, its **relations**, which are stored, and its **permissions**, which are computed from relations:

```
definition user {}

definition team {
	relation member: user | team#member
}

definition folder {
	relation parent: folder
	relation editor: user | team#member
	relation viewer: user | user:* | team#member
	permission edit = editor + parent->edit
	permission view = viewer + edit + parent->view
}

definition document {
	relation parent: folder
	relation owner: user
	relation editor: user | team#member
	relation banned: user
	permission edit = owner + editor + parent->edit
	permission view = (edit + parent->view) - banned
}
```

A relation lists the subjects it accepts, and a write of anything else is refused. A permission combines relations and other permissions:

- `+` is a union;
- `&` is an intersection;
- `-` subtracts, as bans do here;
- `parent->edit` follows the `parent` relation and asks `edit` on what it points to. Arrows are how permissions flow down folders, projects and organisations.

You write only relations, never permissions. The schema language, its precedence rules and what a schema change may strand are in [the schema docs](schema.md).

## Checks

A check asks whether a subject has a permission or relation on one object. tupl starts at the object's permission and follows its expression. A relation reads the stored relationships, and a subject set among them asks the same of its object, as when team eng's members are checked. An arrow moves to the related objects, and the operators combine what the branches find.

Three rules hold for every answer:

- **Deny unless explicit.** Only `RESULT_HAS_PERMISSION` allows. An error, a missing field or a result your client doesn't know is a denial, in every SDK.
- **Errors are never answers.** If the datastore fails, the check fails. It never says "allowed", and it never guesses.
- **Cycles are fine, and undefined is an error.** Groups that contain each other and folders that are each other's parents grant only what the relationships support. A cycle through a subtraction can make an answer undefined, and then the check says so.

A check can return an **explanation**: the relationships that grant access, or where each path stopped. **Expand** shows the whole tree of who has a relation or permission on one object.

## Lookups

Two questions go the other way:

- **LookupResources:** which documents can alice view? tupl walks back from alice through the relationships and permissions that could reach her, to find the candidates. Then it checks each candidate, so bans and intersections apply exactly as in a check. Its cost grows with what alice can reach, not with the number of documents.
- **LookupSubjects:** which users can view the readme? It lists the users the store mentions who can. It also says whether everyone else can, for example through a wildcard.

Both return pages, and every page reads the same revision.

## Expiring relationships

A relationship can carry an expiration, such as access for the length of a contract or a ban for a week. Until then it counts like any other, and from then on it counts as absent everywhere, without a write. The schema says which subject types may expire (`user with expiration`). See [expiring relationships](schema.md#expiring-relationships).

## Revisions and consistency

Every write makes a new **revision** of the store, and every read happens at one revision. A reply names it with an opaque token: `writtenAt` for a write, `checkedAt` or `readAt` for a read.

Revisions are how tupl avoids the "new enemy" problem. Say you remove bob from a folder, then put a secret document in it. A check that reads an old revision could still let bob see the secret. So pass your write's token on the reads that must see it, as `atLeastAsFresh`, on any server. By default, reads favour speed: they use the newest revision the server has seen, at most a few seconds old. See [consistency](server.md#consistency).

A result at a revision never changes, so tupl caches checks and lookup walks by revision and never needs to purge them. A write just moves reads to a newer revision.

## Embedded, served, or in the browser

The same engine runs in three places:

- **Embedded:** a Go program imports tupl and checks in process, against a datastore it opens.
- **Served:** `tupl serve` runs it as a server, with API keys, metrics and decision logs. Other languages call it through the SDKs, or with a plain HTTP POST of JSON. The [API reference](api.md) lists every method.
- **In the browser:** the playground runs it as WebAssembly.

The Go client and the embedded library share one interface, so a Go program can move between them without changing its calls. Relationships live in a **datastore**: memory, SQLite, PostgreSQL, MongoDB or Redis. See [datastores](datastore.md).

## Moving from another system

If access control already lives somewhere else, you can run tupl beside it before you trust it. Shadow mode compares the two systems' decisions on live traffic. Replay checks the old system's past decisions offline. Compare lists every difference in all the access both give. A guarded import refuses a translation that would give more access than the old system. See [migrating to tupl](migration.md).

## What tupl leaves to you

- **Authentication.** tupl trusts the subject you name. Your application decides who the user is.
- **Ids.** Ids are case-sensitive ASCII, so normalise emails and similar ids in your application.
- **Acting on the answer.** tupl decides; your application enforces.
- **The request's facts.** A relationship can hold under a [caveat](schema.md#caveats), a condition decided at check time, such as coming from the office network. tupl can't see the request: your application sends what a caveat needs as the check's context. A check without it answers conditional, which is not an allow.
