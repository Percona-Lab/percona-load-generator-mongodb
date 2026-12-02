package mongo

import (
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func ordersDef() config.CollectionDefinition {
	return config.CollectionDefinition{DatabaseName: "shop", Name: "orders", Fields: map[string]config.CollectionField{
		"status":  {Type: "string", Enum: []interface{}{"value_1", "value_2"}},
		"created": {Type: "date"},
		"address": {Type: "object", Fields: map[string]config.CollectionField{"city": {Type: "string", Enum: []interface{}{"value_9"}}}},
		"items": {Type: "array", ArraySize: 2, Items: &config.CollectionField{Type: "object", Fields: map[string]config.CollectionField{
			"qty": {Type: "int", Min: genIntPtr(5), Max: genIntPtr(5)},
		}}},
	}}
}

func genIntPtr(n int) *int { return &n }

func TestResolveGeneratedValuesLeavesOtherUpdatesAlone(t *testing.T) {
	update := map[string]interface{}{"$set": map[string]interface{}{"status": "<string>", "n": 1}}
	rng := rand.New(rand.NewSource(1))
	got := resolveGeneratedValues(update, ordersDef(), rng)
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(update).Pointer() {
		t.Fatal("an update without the marker must be sent as is")
	}
	// No random draw was consumed.
	if rng.Int63() != rand.New(rand.NewSource(1)).Int63() {
		t.Fatal("rng advanced")
	}
	if resolveGeneratedValues(nil, ordersDef(), rng) != nil {
		t.Fatal("nil update")
	}
}

func TestResolveGeneratedValuesFromDefinition(t *testing.T) {
	update := map[string]interface{}{
		"$set": map[string]interface{}{
			"status":       config.GeneratedValue,
			"created":      config.GeneratedValue,
			"address.city": config.GeneratedValue,
			"items.0.qty":  config.GeneratedValue,
			"undefined":    config.GeneratedValue,
			"literal":      "kept",
		},
		"$unset": map[string]interface{}{"old": ""},
	}
	got := resolveGeneratedValues(update, ordersDef(), rand.New(rand.NewSource(7)))
	set := got["$set"].(map[string]interface{})
	if s := set["status"]; s != "value_1" && s != "value_2" {
		t.Fatalf("status = %v", s)
	}
	if _, ok := set["created"].(time.Time); !ok {
		t.Fatalf("created = %T", set["created"])
	}
	if set["address.city"] != "value_9" {
		t.Fatalf("address.city = %v", set["address.city"])
	}
	if set["items.0.qty"] != int32(5) {
		t.Fatalf("items.0.qty = %#v", set["items.0.qty"])
	}
	if s, ok := set["undefined"].(string); !ok || s == config.GeneratedValue {
		t.Fatalf("undefined = %v", set["undefined"])
	}
	if set["literal"] != "kept" || !reflect.DeepEqual(got["$unset"], update["$unset"]) {
		t.Fatalf("other values changed: %v", got)
	}
	if update["$set"].(map[string]interface{})["status"] != config.GeneratedValue {
		t.Fatal("the query definition was modified")
	}
	// Same stream, same values (deterministic runs). Dates are relative to
	// the generator's reference time, which is fixed only in seeded runs.
	again := resolveGeneratedValues(update, ordersDef(), rand.New(rand.NewSource(7)))
	delete(set, "created")
	delete(again["$set"].(map[string]interface{}), "created")
	if !reflect.DeepEqual(got, again) {
		t.Fatalf("not deterministic:\n%v\n%v", got, again)
	}
}

func TestPickWeighted(t *testing.T) {
	plain := []config.QueryDefinition{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	// Without weights: exactly the draw used before weights existed.
	for seed := int64(0); seed < 20; seed++ {
		want := plain[rand.New(rand.NewSource(seed)).Intn(3)].Name
		if got := pickWeighted(plain, rand.New(rand.NewSource(seed))).Name; got != want {
			t.Fatalf("seed %d: %s, want %s", seed, got, want)
		}
	}
	weighted := []config.QueryDefinition{{Name: "heavy", Weight: 9}, {Name: "light"}}
	rng := rand.New(rand.NewSource(3))
	heavy := 0
	for i := 0; i < 10000; i++ {
		if pickWeighted(weighted, rng).Name == "heavy" {
			heavy++
		}
	}
	if heavy < 8700 || heavy > 9300 {
		t.Fatalf("heavy picked %d/10000, want about 9000", heavy)
	}
}

func TestGeneratedFilterPlaceholder(t *testing.T) {
	col := ordersDef()
	col.Fields["_id"] = config.CollectionField{Type: "objectid"}
	id := bson.NewObjectID()
	// With an existing record: its value, whatever the type.
	po := &placeholderOptions{rng: rand.New(rand.NewSource(1)), useExisting: true, existingRecord: map[string]interface{}{"_id": id}, col: &col}
	f := map[string]interface{}{"_id": config.GeneratedValue}
	processFilterPlaceholders(f, po, "")
	if f["_id"] != id {
		t.Fatalf("_id = %#v, want the existing record's", f["_id"])
	}
	// Without one: generated from the definition, with its type.
	f = map[string]interface{}{"_id": config.GeneratedValue, "status": config.GeneratedValue}
	processRecursiveForCollection(f, rand.New(rand.NewSource(1)), nil, col, "shop.orders", 0)
	if _, ok := f["_id"].(bson.ObjectID); !ok {
		t.Fatalf("_id = %#v", f["_id"])
	}
	if s := f["status"]; s != "value_1" && s != "value_2" {
		t.Fatalf("status = %v", s)
	}
	// Without a definition (callers that have none): a random string.
	f = map[string]interface{}{"x": config.GeneratedValue}
	processRecursive(f, rand.New(rand.NewSource(1)))
	if s, ok := f["x"].(string); !ok || s == config.GeneratedValue {
		t.Fatalf("x = %#v", f["x"])
	}
}

func TestExecutableQueryShowsGeneratedValues(t *testing.T) {
	q := config.QueryDefinition{Operation: "updateOne", Update: map[string]interface{}{"$set": map[string]interface{}{"status": config.GeneratedValue}}}
	sent := resolveGeneratedValues(q.Update, ordersDef(), rand.New(rand.NewSource(1)))
	req := &opRequest{opType: "updateOne", col: ordersDef(), q: q, update: sent, filterMap: map[string]interface{}{}}
	if got := req.executableQuery().Update; !reflect.DeepEqual(got, sent) {
		t.Fatalf("sample update = %v, want the update as sent %v", got, sent)
	}
}

func TestExecutableQueryShowsGeneratedValuesDeterministic(t *testing.T) {
	q := config.QueryDefinition{Operation: "updateOne", Update: map[string]interface{}{"$set": map[string]interface{}{"status": config.GeneratedValue}}}
	sent := canonicalValue(resolveGeneratedValues(q.Update, ordersDef(), rand.New(rand.NewSource(1))))
	req := &opRequest{opType: "updateOne", col: ordersDef(), q: q, update: sent, filterMap: map[string]interface{}{}}
	set, _ := req.executableQuery().Update["$set"].(bson.D)
	if len(set) != 1 || set[0].Key != "status" || set[0].Value == config.GeneratedValue {
		t.Fatalf("sample update = %v, want the update as sent %v", req.executableQuery().Update, sent)
	}
}
