package mongo

import (
	"math/rand"
	"testing"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
)

var globalMix = map[string]int{"find": 20, "update": 20, "delete": 10, "insert": 20, "aggregate": 10, "transaction": 20}

func TestSelectionWithoutWeightsOrMixIsUnchanged(t *testing.T) {
	cols := []config.CollectionDefinition{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	for seed := int64(0); seed < 200; seed++ {
		// What the runner did before collection weights and mixes existed.
		old := rand.New(rand.NewSource(seed))
		wantCol := cols[old.Intn(len(cols))]
		wantOp := selectOperation(globalMix, old)
		wantInner := selectOperation(globalMix, old)
		if wantInner == "aggregate" || wantInner == "transaction" {
			wantInner = "find"
		}

		rng := rand.New(rand.NewSource(seed))
		col := pickCollection(cols, rng)
		op := nextOperation(col, globalMix, rng)
		inner := innerOperation(col, globalMix, rng)
		if col.Name != wantCol.Name || op != wantOp || inner != wantInner {
			t.Fatalf("seed %d: got %s/%s/%s, want %s/%s/%s", seed, col.Name, op, inner, wantCol.Name, wantOp, wantInner)
		}
	}
}

func TestPickCollectionWeighted(t *testing.T) {
	cols := []config.CollectionDefinition{{Name: "big", Weight: 9}, {Name: "small"}}
	rng := rand.New(rand.NewSource(5))
	big := 0
	for i := 0; i < 10000; i++ {
		if pickCollection(cols, rng).Name == "big" {
			big++
		}
	}
	if big < 8700 || big > 9300 {
		t.Fatalf("big picked %d/10000, want about 9000", big)
	}
}

func TestCollectionMix(t *testing.T) {
	inserts := config.CollectionDefinition{Name: "log", OperationMix: &config.OperationMix{Insert: 100}}
	updates := config.CollectionDefinition{Name: "orders", OperationMix: &config.OperationMix{Update: 80, Delete: 20}}
	rng := rand.New(rand.NewSource(11))
	counts := map[string]int{}
	txns := 0
	for i := 0; i < 10000; i++ {
		switch op := nextOperation(inserts, globalMix, rng); op {
		case "transaction":
			txns++ // the run's mix still decides transactions
		case "insert":
		default:
			t.Fatalf("insert-only collection got %s", op)
		}
		counts[nextOperation(updates, globalMix, rng)]++
		for _, col := range []config.CollectionDefinition{inserts, updates} {
			if op := innerOperation(col, globalMix, rng); op == "find" || op == "transaction" || op == "aggregate" {
				t.Fatalf("inner operation on %s = %s", col.Name, op)
			}
		}
	}
	if txns < 1700 || txns > 2300 {
		t.Fatalf("transactions %d/10000, want about 2000 (transaction_percent)", txns)
	}
	if counts["insert"] != 0 || counts["find"] != 0 || counts["aggregate"] != 0 {
		t.Fatalf("orders got operations outside its mix: %v", counts)
	}
	updatesN := counts["updateOne"] + counts["updateMany"]
	deletesN := counts["deleteOne"] + counts["deleteMany"]
	if r := float64(updatesN) / float64(updatesN+deletesN); r < 0.77 || r > 0.83 {
		t.Fatalf("orders update share %.2f, want about 0.80 (%v)", r, counts)
	}
}

func TestFastPathOnlyWithoutCollectionMix(t *testing.T) {
	intKey := map[string]config.CollectionField{"_id": {Type: "int"}}
	if !fastPathAllowed(config.CollectionDefinition{Name: "generic", Fields: intKey}) {
		t.Fatal("collections without their own mix keep the optimized path")
	}
	if fastPathAllowed(config.CollectionDefinition{Name: "oplog", Fields: intKey, OperationMix: &config.OperationMix{Insert: 100}}) {
		t.Fatal("a collection with its own mix must send operations individually")
	}
}
