# docker-compose files

One file per datastore. Each runs the tupl server from this repository's Dockerfile, with the API on port 8080 and the admin endpoints on 9090, and expects a keys file at `./keys` (make one with `tupl key new`). Database passwords come from the environment; nothing secret is in the files.

```
tupl key new --scope admin --name ops   # put the printed line in ./keys
POSTGRES_PASSWORD=... docker compose -f postgres.yaml up
```

These files are written but not yet tested: the machine they were written on had no working Docker daemon.
