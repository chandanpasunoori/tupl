# Migrating to tupl

Moving an application's access control from another system to tupl is safe when you can see every place the two disagree, before the switch and after it. tupl has three tools for that:

- **Shadow mode**: the application sends the old system's decision with each check, and the server counts every outcome and logs each disagreement with its cause. See [comparing with another system](server.md#comparing-with-another-system).
- **Replay**: check a file of the old system's past decisions against tupl, offline.
- **Compare**: list all the access two sources give, and report every difference: the old system's complete access against tupl, or the schema in use against a new one.
- **A guarded import**: plan an import of translated relationships before writing it, and refuse one that would give access the old system doesn't.

Replay and compare run on a snapshot in memory: a validation file, a listing, or a server's schema and relationships read at one revision. They never put their work on a production server.

## The steps

A migration that never surprises anyone goes in this order. Until the last step, the old system still decides, so going back is always a configuration change.

1. **Model.** Write the old system's rules as a schema. Write a [validation file](schema.md#validation-files) with the cases you know: who must and mustn't have access, and why. `tupl validate` runs it, and the [playground](https://chandanpasunoori.github.io/tupl/playground/) lets you try changes.
2. **Translate.** Turn the old system's grants into relationships, a line each. Export from the old system a listing of all the access it gives, a line per access, for the types and permissions you're moving.
3. **Plan the import.** `tupl rel import translated.txt --dry-run --legacy listing.txt` shows what the import would give and take away, and whether anything widens beyond the listing. Fix the translation or the schema until nothing does. See [importing and backfilling](#importing-and-backfilling).
4. **Import, and keep it current.** Import with `--legacy`, which refuses the import if anything widens. From then on, the application writes every change to both systems.
5. **Replay.** Check a file of the old system's recent decisions against tupl, offline: `tupl replay decisions.txt server`. See [replay](#replay).
6. **Compare everything.** `tupl compare listing.txt server` lists every access only one side gives, grouped by cause. Repeat steps 3 to 6 until the differences are ones you meant. See [compare](#compare).
7. **Shadow.** In production, send the old system's decision with each check, as `legacy_allowed` ([below](#shadow-mode-from-each-sdk)). tupl counts how the answers compare and logs each disagreement with its cause, and the application still acts on the old answer. Alert on any `tupl_allows`. Watch `tupl_denies` fall to zero, or to the differences you meant.
8. **Switch.** Act on tupl's answer. Keep sending the old system's decision for as long as it runs, so a regression shows up in the same counter.
9. **Retire.** Stop writing to the old system, then stop sending its decision.

Every step before 8 is safe to repeat, and none of them change what users can do.

## Shadow mode from each SDK

Send the old system's decision with each check you already make. tupl answers as usual, and counts how the two compare in `tupl_compared_checks_total`. See [comparing with another system](server.md#comparing-with-another-system) for the outcomes, the decision log and the alert to set.

| SDK | The check, carrying the old system's decision |
| :-- | :-- |
| Go | `z.Check(ctx, tupl.User("alice").Can("view").On("document", "readme").ComparedWith(legacyAllowed))` |
| TypeScript | `await z.check(user("alice").can("view").on("document", "readme").comparedWith(legacyAllowed))` |
| Python | `z.check(user("alice").can("view").on("document", "readme").compared_with(legacy_allowed))` |
| Rust | `z.check(&user("alice").can("view").on("document", "readme").compared_with(legacy_allowed)).await?` |
| Java | `z.check(user("alice").can("view").on("document", "readme").comparedWith(legacyAllowed))` |
| C | `req.legacy = legacy_allowed ? TUPL_LEGACY_ALLOWED : TUPL_LEGACY_DENIED;` before `tupl_check`; `TUPL_LEGACY_NONE`, zero, sends none |
| C++ | `z.check(tupl::user("alice").can("view").on("document", "readme").compared_with(legacy_allowed))` |
| Zig | `req.legacy_allowed = legacy_allowed;` before the check; `null`, the default, sends none |

Each SDK's README shows it in full. Over HTTP, as JSON:

```
POST /tupl.v1.PermissionsService/Check
{"resource":{"type":"document","id":"readme"},"permission":"view","subject":{"type":"user","id":"alice"},"legacyAllowed":true}
```

In a BulkCheck, each item takes its own `legacyAllowed`. Leave it out of a check the old system didn't decide: a check without it isn't compared.

## Replay

```
tupl replay decisions.txt server        # against the server's data, cross-checked there
tupl replay decisions.txt model.yaml    # against a validation file's schema and relationships
```

A record is one decision of the old system, a line each:

```
document:readme#view@user:alice allow
document:plan#view@user:cy allow {"user_ip": "10.1.2.3"}
{"resource": "document:readme", "permission": "view", "subject": "user:alice", "allowed": false}
{"resource": "document:plan", "permission": "view", "subject": "user:cy", "allowed": true, "context": {"user_ip": "10.1.2.3"}}
```

A record may carry a context, a JSON object after the decision or a `context` field, for the [caveats'](schema.md#caveats) parameters the old system's request had. tupl's answer counts as allowed only when it is: a conditional one, resting on a caveat the context doesn't decide, counts as a denial.

The file is read as it streams, and a bad line stops the replay with its line number: a decision other than `allow` or `deny`, a wildcard subject, something after the decision that isn't a JSON object, or a JSON field that isn't one of those five. The report groups the records where tupl decides otherwise, the ones that widen access first, by resource type, permission and cause (see [causes](#causes)), with a few examples of each.

Two checks make sure the report means something. Each fails the replay with exit status 2:

- **The control.** Every record is also checked against the same schema with every permission made nil and no relationships, where nothing is allowed. There, exactly the records the old system allowed must differ, and at least one must exist: otherwise a working tupl and an empty one would look the same.
- **The cross-check.** When the source is a server, a random sample of records (`--cross-check`, 100 by default, `--seed` for the draw) is also checked on the server, at the snapshot's revision. Any disagreement means the snapshot isn't what the server enforces.

## Compare

```
tupl compare server model.yaml
tupl compare server server --b-schema new.zed       # what a schema change would change
tupl compare old-system.txt server                  # a listing of all the access the old system gives
```

A listing has a line for each access, `document:readme#view@user:alice`. It is complete: what it doesn't list is denied, for each resource type and permission it mentions.

Compare enumerates the subjects without a relation that either side names, such as `user:alice`, plus one subject of each type that no relationship names (`user:tupl-unseen`), so that access given to everyone, as by a wildcard, shows up. A subject set such as `group:eng#member` isn't enumerated itself, but the access it gives its members is. For each subject, each side walks back from it to find what it may reach, then checks each candidate. The report lists the type and permission pairs only one side has, and groups each difference by the allowing side's cause and the denying side's.

Its control compares A with B stripped of every permission, which must differ by exactly what A allows, and A must allow something.

Subjects are compared in parallel (`-j`, one per CPU by default), and the report is the same byte for byte whatever the number. At the spec's target size, 5,000 users and 199,564 relationships (`internal/workload`), comparing the schema with one that no longer subtracts banned users takes **3 min 40 s** on an Apple M1 Max with 10 workers. That covers 6,002 subjects and about 59.9 million accesses on each side, and finds 235 differences in 9 groups. Peak memory is 2.2 GB. The time grows with the access the sources give, not with the number of objects.

## Importing and backfilling

`tupl rel import` writes relationships in batches of 1,000. Each is written as a touch, so a rerun, after an interruption say, writes nothing twice and ends in the same state. An import that fits in one batch is written at once.

A larger one passes through states in between, so the import orders its writes. First come the relationships that can take access away: those whose relation feeds the subtracted side of an exclusion, directly or through the permissions, arrows and subject sets that side uses, such as bans. Then come the rest, each part in file order. Once the first part is written, every state on the way is a subset of the end state. A run stopped there, by a failure or Ctrl-C, never gives access the finished import wouldn't, and a rerun completes it. While the first part is being written, states can still differ from both ends: a relationship in it may also grant access, and an exclusion nested in a subtracted side reverses again. A first part of up to 1,000 relationships is a single batch, so it has no state in between.

Before writing a translation of the old system's grants, plan it:

```
tupl rel import translated.txt --dry-run                         # what it would give and take away
tupl rel import translated.txt --legacy old-system.txt           # refuse if anything widens
tupl rel import translated.txt --legacy old-system.txt --allow-widening
```

A plan reads the server's schema and relationships at one revision and applies the file in memory, writing nothing. It reports the relationships that are new and those already stored, counting a repeated line once. Then it reports the access the import gives and the access it takes away, grouped by cause as in compare, and any check tupl couldn't answer, such as an undefined one in a cycle. A check like that denies when it happens, so it doesn't refuse an import, but the plan always shows it. An import can take access away: a new relationship in the subtracted side of an exclusion does that.

`--legacy` names a listing of all the access the old system allows, as for compare. The whole store after the import is compared with it, for the types and permissions it mentions. Anything tupl would allow that the listing doesn't is **widening**, and the import is refused, writing nothing, with exit status 1. Widening is never silent:

- A translation that widens is refused until it's fixed, or until you choose to accept it with `--allow-widening`, which writes and then reports what widens.
- Widening is judged on the whole store, not on what an import adds. Widening let through once, or written by any other means, keeps every later guarded import refused until it's fixed or accepted again. A rerun of an accepted import is refused too.
- The access the old system allows that tupl still doesn't give is listed as well, as what's left to import.

With `--dry-run`, the plan is all that happens: exit 1 if anything widens, 0 if not. The plan judges the snapshot it read. A write made between the plan and the import isn't in it, so plan and import when nothing else is writing.

There is no option yet to delete, during an import, the relationships a file no longer has (a sync). Deleting first would narrow access mid-run, and that is an outage on a large store.

## Expirations

Replay and compare each judge [expirations](schema.md#expiring-relationships) at one moment, printed in the report as "expirations judged at …" and in JSON as `now`. By default it's when the run starts. `--now 2026-12-31T00:00:00Z` sets another moment for replay and compare, such as the moment the old system's decisions were made. An import's plan always judges at its start, since whether an import widens access is a question about now.

A snapshot keeps every relationship as stored, expired or not, and the run's moment decides. A snapshot read from a server comes through its export, which leaves out what had already expired when it was read. So a `--now` earlier than the read can't bring those back: for a moment in the past, use a validation file or a listing as the source. A replay's cross-check asks the server, which judges at its own time, so a replay with `--now` on a server needs `--cross-check 0`.

## Causes

Shadow mode, replay and compare word causes the same way:

- When access is allowed: `via` and the path that grants it, its relationships with the ids left out, such as `via document#parent@folder > folder#viewer@group#member > group#member@user`.
- When it is conditional: `conditional (missing: user_ip)`, the caveat parameters the record's context lacked.
- When it is denied, the first that fits: `unknown_subject` (no relationship names the subject, which usually means it was never imported), `unknown_resource`, `excluded document#banned`, `intersection document#approved`, or `no_grant`.
- For a listing: `listed` and `not listed`.

## Exit status

For replay and compare: 0 when nothing differs, 1 when something does (a report follows), 2 when the tool couldn't run, a record was bad, or a control or cross-check failed. For a guarded import: 0 when it was written, or for a dry run when nothing widens; 1 when it widens and was refused, or for a dry run when it would widen; 2 when it couldn't run.
