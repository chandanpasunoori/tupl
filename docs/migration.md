# Migrating to zbar

Moving an application's access control from another system to zbar is safe when you can see every place the two disagree, before the switch and after it. zbar has three tools for that:

- **Shadow mode**: the application sends the old system's decision with each check, and the server counts every outcome and logs each disagreement with its cause. See [comparing with another system](server.md#comparing-with-another-system).
- **Replay**: check a file of the old system's past decisions against zbar, offline.
- **Compare**: list all the access two sources give, and report every difference: the old system's complete access against zbar, or the schema in use against a new one.

Replay and compare run on a snapshot in memory: a validation file, a listing, or a server's schema and relationships read at one revision. They never put their work on a production server.

## Replay

```
zbar replay decisions.txt server        # against the server's data, cross-checked there
zbar replay decisions.txt model.yaml    # against a validation file's schema and relationships
```

A record is one decision of the old system, a line each:

```
document:readme#view@user:alice allow
{"resource": "document:readme", "permission": "view", "subject": "user:alice", "allowed": false}
```

The file is read as it streams, and a bad line stops the replay with its line number: a decision other than `allow` or `deny`, a wildcard subject, or a JSON field that isn't one of those four. The report groups the records where zbar decides otherwise, the ones that widen access first, by resource type, permission and cause (see [causes](#causes)), with a few examples of each.

Two checks make sure the report means something. Each fails the replay with exit status 2:

- **The control.** Every record is also checked against the same schema with every permission made nil and no relationships, where nothing is allowed. There, exactly the records the old system allowed must differ, and at least one must exist: otherwise a working zbar and an empty one would look the same.
- **The cross-check.** When the source is a server, a random sample of records (`--cross-check`, 100 by default, `--seed` for the draw) is also checked on the server, at the snapshot's revision. Any disagreement means the snapshot isn't what the server enforces.

## Compare

```
zbar compare server model.yaml
zbar compare server server --b-schema new.zed       # what a schema change would change
zbar compare old-system.txt server                  # a listing of all the access the old system gives
```

A listing has a line for each access, `document:readme#view@user:alice`. It is complete: what it doesn't list is denied, for each resource type and permission it mentions.

Compare enumerates the subjects without a relation that either side names, such as `user:alice`, plus one subject of each type that no relationship names (`user:zbar-unseen`), so that access given to everyone, as by a wildcard, shows up. A subject set such as `group:eng#member` isn't enumerated itself, but the access it gives its members is. For each subject, each side walks back from it to find what it may reach, then checks each candidate. The report lists the type and permission pairs only one side has, and groups each difference by the allowing side's cause and the denying side's.

Its control compares A with B stripped of every permission, which must differ by exactly what A allows, and A must allow something.

Subjects are compared in parallel (`-j`, one per CPU by default), and the report is the same byte for byte whatever the number. At the spec's target size, 5,000 users and 199,564 relationships (`internal/workload`), comparing the schema with one that no longer subtracts banned users takes **3 min 40 s** on an Apple M1 Max with 10 workers. That covers 6,002 subjects and about 59.9 million accesses on each side, and finds 235 differences in 9 groups. Peak memory is 2.2 GB. The time grows with the access the sources give, not with the number of objects.

## Causes

Shadow mode, replay and compare word causes the same way:

- When access is allowed: `via` and the path that grants it, its relationships with the ids left out, such as `via document#parent@folder > folder#viewer@group#member > group#member@user`.
- When it is denied, the first that fits: `unknown_subject` (no relationship names the subject, which usually means it was never imported), `unknown_resource`, `excluded document#banned`, `intersection document#approved`, or `no_grant`.
- For a listing: `listed` and `not listed`.

## Exit status

0 when nothing differs, 1 when something does (a report follows), 2 when the tool couldn't run, a record was bad, or a control or cross-check failed.
