// Writes the traffic captured in oplog.bson (see gen_fixture.sh). Every
// value an application would own contains "canary" (strings) or a canary
// number, so tests can prove none of them reaches the derived definitions.
const shop = db.getSiblingDB("shop");
const analytics = db.getSiblingDB("analytics");

// Unique index on an empty collection: a createIndexes entry.
shop.orders.createIndex({ customer_email: 1 }, { unique: true });

const statuses = ["canary_pending", "canary_shipped", "canary_done"];
const orders = [];
for (let i = 0; i < 60; i++) {
  const prefs = {};
  for (let k = 0; k < 3; k++) prefs["canary_key_" + i + "_" + k + "@example.test"] = k;
  orders.push({
    customer_email: "canary.user" + i + "@example.test",
    status: statuses[i % 3],
    total: 987654.25 + i,
    qty: NumberInt(i % 7),
    items: [{ sku: "CANARYSKU-" + i, price: NumberDecimal("31337.07") }],
    address: { city: "CanaryCity", zip: "CANARY-ZIP-" + i },
    created: new Date(),
    prefs: prefs,
  });
}
shop.orders.insertMany(orders);

// Index builds on a non-empty collection: startIndexBuild/commitIndexBuild.
shop.orders.createIndex(
  { status: 1, created: -1 },
  { name: "status_created_partial", partialFilterExpression: { status: "canary_pending" } }
);
shop.orders.createIndex({ created: 1 }, { name: "created_ttl", expireAfterSeconds: 3600 });
shop.orders.createIndex({ total: 1 }, { name: "total_partial_range", partialFilterExpression: { total: { $gt: 987654 } } });

const ids = shop.orders.find({}, { _id: 1 }).sort({ _id: 1 }).toArray().map((d) => d._id);
for (let i = 0; i < 20; i++) {
  shop.orders.updateOne({ _id: ids[i] }, { $set: { status: "canary_shipped" }, $inc: { qty: NumberInt(1) } });
}
for (let i = 20; i < 30; i++) {
  shop.orders.updateOne({ _id: ids[i] }, { $set: { "address.city": "CanaryTown" } });
}
for (let i = 30; i < 35; i++) {
  shop.orders.updateOne({ _id: ids[i] }, { $push: { items: { sku: "CANARYSKU-X" + i, price: NumberDecimal("31337.08") } } });
}
for (let i = 35; i < 38; i++) {
  shop.orders.updateOne({ _id: ids[i] }, { $set: { "items.0.sku": "CANARYSKU-Y" + i } });
}
shop.orders.updateOne({ _id: ids[38] }, { $unset: { prefs: "" } });
shop.orders.replaceOne(
  { _id: ids[39] },
  { customer_email: "canary.replaced@example.test", status: "canary_done", total: 987000.5, qty: NumberInt(3) }
);
shop.orders.updateMany({ status: "canary_done" }, { $set: { archived: true } });
for (let i = 40; i < 45; i++) shop.orders.deleteOne({ _id: ids[i] });

// Integer _ids and a transaction across two collections.
for (let i = 0; i < 10; i++) {
  shop.customers.insertOne({ _id: NumberInt(424242 + i), name: "Canary Person " + i, tier: NumberInt(i % 2) });
}
const session = db.getMongo().startSession();
for (let t = 0; t < 3; t++) {
  session.startTransaction();
  const s = session.getDatabase("shop");
  s.customers.updateOne({ _id: NumberInt(424242 + t) }, { $set: { tier: NumberInt(5) } });
  s.orders.updateOne({ _id: ids[50 + t] }, { $set: { status: "canary_pending" } });
  s.orders.insertOne({ customer_email: "canary.tx" + t + "@example.test", status: "canary_pending", total: 987777.5, qty: NumberInt(1) });
  session.commitTransaction();
}
session.startTransaction();
session.getDatabase("shop").customers.updateOne({ _id: NumberInt(424250) }, { $set: { tier: NumberInt(9) } });
session.abortTransaction(); // never reaches the oplog
session.endSession();

// DDL and an unselected database.
shop.tmp.insertOne({ note: "canary temporary" });
shop.tmp.renameCollection("tmp2");
shop.tmp2.drop();
shop.runCommand({ collMod: "customers", validationLevel: "moderate" });
for (let i = 0; i < 5; i++) analytics.events.insertOne({ kind: "canary_event", n: i });
