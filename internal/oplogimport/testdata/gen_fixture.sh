#!/usr/bin/env bash
# Regenerates oplog.bson and oplog.ndjson from a throwaway single-node replica
# set (needs mongod, mongosh, mongodump, bsondump on PATH). Usage:
#   internal/oplogimport/testdata/gen_fixture.sh [port]
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
port="${1:-27931}"
work="$(mktemp -d)"
trap 'mongosh --quiet --port "$port" --eval "db.getSiblingDB(\"admin\").shutdownServer()" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT

mongod --replSet rs0 --port "$port" --bind_ip 127.0.0.1 --dbpath "$work" --logpath "$work/mongod.log" --fork >/dev/null
mongosh --quiet --port "$port" --eval 'rs.initiate({_id: "rs0", members: [{_id: 0, host: "127.0.0.1:'"$port"'"}]})' >/dev/null
until mongosh --quiet --port "$port" --eval 'db.hello().isWritablePrimary' | grep -q true; do sleep 0.5; done

# Only the entries written by gen_fixture.js.
start="$(mongosh --quiet --port "$port" --eval 'const ts = db.getSiblingDB("local").oplog.rs.find().sort({$natural: -1}).limit(1).next().ts; print(ts.t + " " + ts.i)')"
read -r t i <<<"$start"
mongosh --quiet --port "$port" "$here/gen_fixture.js" >/dev/null
mongodump --quiet --port "$port" -d local -c oplog.rs \
  --query '{"ts": {"$gt": {"$timestamp": {"t": '"$t"', "i": '"$i"'}}}}' --out "$work/dump"
cp "$work/dump/local/oplog.rs.bson" "$here/oplog.bson"
bsondump --quiet "$here/oplog.bson" > "$here/oplog.ndjson"
echo "wrote $(wc -c < "$here/oplog.bson") bytes"
