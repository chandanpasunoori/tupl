#!/usr/bin/env bash
# Starts and stops throwaway MongoDB and Redis servers for the tests, on
# 127.0.0.1 and non-default ports, with their data under $TMPDIR. Never a
# system service.
# Usage: scripts/testdb.sh mongo-start|mongo-stop|mongo-uri|redis-start|redis-stop|redis-url
set -euo pipefail

base=${TMPDIR:-/tmp}
base=${base%/}
mongo_dir=$base/tupl-mongo
mongo_port=27317
redis_dir=$base/tupl-redis
redis_port=6389

mongo_up() { mongosh --quiet --port "$mongo_port" --eval 'db.runCommand({ping: 1})' >/dev/null 2>&1; }
# Listening means it replies at all: redis-cli exits 0 on an error reply,
# such as LOADING while the server reads its data back in. Up means PONG.
redis_listening() { redis-cli -p "$redis_port" ping >/dev/null 2>&1; }
redis_up() { [ "$(redis-cli -p "$redis_port" ping 2>/dev/null)" = PONG ]; }

case ${1:-} in
mongo-start)
  mkdir -p "$mongo_dir"
  if ! mongo_up; then
    # mongod can't --fork on macOS, so run it in the background.
    mongod --replSet rs0 --bind_ip 127.0.0.1 --port "$mongo_port" --dbpath "$mongo_dir" \
      --logpath "$mongo_dir/mongod.log" --pidfilepath "$mongo_dir/mongod.pid" >/dev/null 2>&1 &
    for _ in $(seq 200); do
      mongo_up && break
      sleep 0.1
    done
    if ! mongo_up; then
      echo "mongod didn't start; see $mongo_dir/mongod.log" >&2
      exit 1
    fi
  fi
  # A single-node replica set: transactions and change streams need one.
  mongosh --quiet --port "$mongo_port" --eval "
    try { rs.status() } catch (e) { rs.initiate({_id: 'rs0', members: [{_id: 0, host: '127.0.0.1:$mongo_port'}]}) }
    for (let i = 0; i < 200 && !db.hello().isWritablePrimary; i++) sleep(100)
    if (!db.hello().isWritablePrimary) quit(1)" >/dev/null
  ;;
mongo-stop)
  if mongo_up; then
    # mongod --shutdown is Linux-only. The shell loses its connection as the
    # server stops, so its exit status means nothing; wait for the port.
    mongosh --quiet --port "$mongo_port" --eval 'db.getSiblingDB("admin").shutdownServer({force: true})' >/dev/null 2>&1 || true
    for _ in $(seq 200); do
      mongo_up || exit 0
      sleep 0.1
    done
    echo "mongod didn't stop" >&2
    exit 1
  fi
  ;;
mongo-uri)
  echo "mongodb://127.0.0.1:$mongo_port/?replicaSet=rs0&directConnection=true"
  ;;
redis-start)
  mkdir -p "$redis_dir"
  if ! redis_listening; then
    # A scratch server starts empty: otherwise it reads back every earlier
    # run's data, which only grows, and answers LOADING until it has.
    rm -rf "$redis_dir/appendonlydir" "$redis_dir/dump.rdb"
    redis-server --port "$redis_port" --bind 127.0.0.1 --dir "$redis_dir" \
      --appendonly yes --appendfsync always --daemonize no \
      --pidfile "$redis_dir/redis.pid" --logfile "$redis_dir/redis.log" &
  fi
  for _ in $(seq 300); do
    redis_up && exit 0
    sleep 0.1
  done
  echo "redis-server didn't answer PONG; see $redis_dir/redis.log" >&2
  exit 1
  ;;
redis-stop)
  if redis_listening; then
    redis-cli -p "$redis_port" shutdown nosave >/dev/null
  fi
  ;;
redis-url)
  echo "redis://127.0.0.1:$redis_port/0"
  ;;
*)
  echo "usage: $0 mongo-start|mongo-stop|mongo-uri|redis-start|redis-stop|redis-url" >&2
  exit 2
  ;;
esac
