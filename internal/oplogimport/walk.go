package oplogimport

import (
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Reasons an entry is not used.
const (
	SkipUnparseable          = "unparseable"
	SkipMalformed            = "malformed"
	SkipNoop                 = "noop"
	SkipFromMigrate          = "from_migrate"
	SkipInternalNamespace    = "internal_namespace"
	SkipUnknownOp            = "unknown_op"
	SkipAbortedTransaction   = "aborted_transaction"
	SkipIncompleteTxn        = "incomplete_transaction"
	SkipNamespaceNotSelected = "namespace_not_selected"
)

// maxBufferedTxnBytes bounds the transaction entries held until their commit
// or abort is seen. Above it, open transactions are counted as committed.
const maxBufferedTxnBytes = 64 << 20

// writeOp is one insert, update, or delete. Its documents are only valid
// during the visit.
type writeOp struct {
	kind byte // 'i', 'u', 'd'
	ns   string
	o    bson.Raw
	o2   bson.Raw
	txn  bool
	ts   uint32
}

type visitor interface {
	write(op *writeOp)
	// ddl is a command other than a transaction; ns is the collection it
	// names, or "" when it names none (for example dropDatabase).
	ddl(ns, db, cmd string, o bson.Raw)
	// txn is one committed transaction, after its writes were visited.
	txn(namespaces map[string]int)
	skip(reason string, n uint64)
}

type openTxn struct {
	ops   []bson.Raw
	ts    uint32
	bytes int
}

// walker turns oplog entries into writes, commands, and committed
// transactions. Transaction entries (applyOps with a session) are held until
// the transaction is known to commit: unprepared transactions commit with
// their last applyOps entry, prepared ones with a commitTransaction entry.
type walker struct {
	v        visitor
	open     map[string]*openTxn
	buffered int
	flushed  bool
	warn     func(format string, args ...interface{})
}

func newWalker(v visitor, warn func(string, ...interface{})) *walker {
	return &walker{v: v, open: map[string]*openTxn{}, warn: warn}
}

func (w *walker) entry(doc bson.Raw) {
	if b, ok := doc.Lookup("fromMigrate").BooleanOK(); ok && b {
		w.v.skip(SkipFromMigrate, 1)
		return
	}
	op, _ := doc.Lookup("op").StringValueOK()
	ns, _ := doc.Lookup("ns").StringValueOK()
	ts, _, _ := doc.Lookup("ts").TimestampOK()
	switch op {
	case "n":
		w.v.skip(SkipNoop, 1)
	case "i", "u", "d":
		w.writeEntry(doc, op[0], ns, ts, false)
	case "c":
		w.command(doc, ns, ts)
	default:
		w.v.skip(SkipUnknownOp, 1)
	}
}

func (w *walker) writeEntry(doc bson.Raw, kind byte, ns string, ts uint32, txn bool) {
	if isInternalNamespace(ns) {
		w.v.skip(SkipInternalNamespace, 1)
		return
	}
	o, ok := doc.Lookup("o").DocumentOK()
	if !ok {
		w.v.skip(SkipMalformed, 1)
		return
	}
	o2, _ := doc.Lookup("o2").DocumentOK()
	w.v.write(&writeOp{kind: kind, ns: ns, o: o, o2: o2, txn: txn, ts: ts})
}

func (w *walker) command(doc bson.Raw, ns string, ts uint32) {
	o, ok := doc.Lookup("o").DocumentOK()
	if !ok {
		w.v.skip(SkipMalformed, 1)
		return
	}
	elems, err := o.Elements()
	if err != nil || len(elems) == 0 {
		w.v.skip(SkipMalformed, 1)
		return
	}
	cmd := elems[0].Key()
	switch cmd {
	case "applyOps":
		w.applyOps(doc, o, ts)
		return
	case "commitTransaction":
		key, ok := txnKey(doc)
		if t := w.open[key]; ok && t != nil {
			w.commit(t)
			w.close(key, t)
		}
		return
	case "abortTransaction":
		key, ok := txnKey(doc)
		if t := w.open[key]; ok && t != nil {
			w.v.skip(SkipAbortedTransaction, uint64(len(t.ops)))
			w.close(key, t)
		}
		return
	}
	db, _, _ := strings.Cut(ns, ".")
	target := ""
	if s, ok := elems[0].Value().StringValueOK(); ok && s != "" {
		if cmd == "renameCollection" {
			target = s // the full source namespace
		} else {
			target = db + "." + s
		}
	}
	if (target != "" && isInternalNamespace(target)) || (target == "" && isInternalDatabase(db)) {
		w.v.skip(SkipInternalNamespace, 1)
		return
	}
	w.v.ddl(target, db, cmd, o)
}

func (w *walker) applyOps(doc, o bson.Raw, ts uint32) {
	arr, ok := o.Lookup("applyOps").ArrayOK()
	if !ok {
		w.v.skip(SkipMalformed, 1)
		return
	}
	vals, err := arr.Values()
	if err != nil {
		w.v.skip(SkipMalformed, 1)
		return
	}
	key, inSession := txnKey(doc)
	_, batchErr := doc.LookupErr("multiOpType")
	if !inSession || batchErr == nil {
		// A plain applyOps command, or a batch of writes the server groups
		// into one entry (multiOpType, MongoDB 8.0 insertMany): its writes,
		// not a transaction.
		for _, v := range vals {
			if inner, ok := v.DocumentOK(); ok {
				w.inner(inner, ts, false)
			}
		}
		return
	}
	t := w.open[key]
	if t == nil {
		t = &openTxn{ts: ts}
		w.open[key] = t
	}
	for _, v := range vals {
		if inner, ok := v.DocumentOK(); ok {
			t.ops = append(t.ops, inner)
		}
	}
	t.bytes += len(doc)
	w.buffered += len(doc)
	partial, _ := o.Lookup("partialTxn").BooleanOK()
	prepare, _ := o.Lookup("prepare").BooleanOK()
	if partial || prepare {
		if w.buffered > maxBufferedTxnBytes {
			w.flushOpen()
		}
		return
	}
	w.commit(t)
	w.close(key, t)
}

func (w *walker) inner(op bson.Raw, ts uint32, txn bool) {
	kind, _ := op.Lookup("op").StringValueOK()
	ns, _ := op.Lookup("ns").StringValueOK()
	switch kind {
	case "i", "u", "d":
		w.writeEntry(op, kind[0], ns, ts, txn)
	case "c":
		w.command(op, ns, ts)
	case "n":
		w.v.skip(SkipNoop, 1)
	default:
		w.v.skip(SkipUnknownOp, 1)
	}
}

func (w *walker) commit(t *openTxn) {
	namespaces := map[string]int{}
	for _, op := range t.ops {
		ns, _ := op.Lookup("ns").StringValueOK()
		kind, _ := op.Lookup("op").StringValueOK()
		if (kind == "i" || kind == "u" || kind == "d") && !isInternalNamespace(ns) {
			namespaces[ns]++
		}
		w.inner(op, t.ts, true)
	}
	if len(namespaces) > 0 {
		w.v.txn(namespaces)
	}
}

func (w *walker) close(key string, t *openTxn) {
	w.buffered -= t.bytes
	delete(w.open, key)
}

// flushOpen counts every open transaction as committed, to keep the held
// entries bounded.
func (w *walker) flushOpen() {
	if !w.flushed {
		w.flushed = true
		w.warn("more than %d MiB of transaction entries were waiting for their commit; open transactions were counted as committed", maxBufferedTxnBytes>>20)
	}
	for key, t := range w.open {
		w.commit(t)
		w.close(key, t)
	}
}

// finish counts transactions whose commit was never seen.
func (w *walker) finish() {
	for key, t := range w.open {
		w.v.skip(SkipIncompleteTxn, uint64(len(t.ops)))
		w.close(key, t)
	}
}

// txnKey identifies a transaction by its session and transaction number.
func txnKey(doc bson.Raw) (string, bool) {
	lsid, err := doc.LookupErr("lsid")
	if err != nil {
		return "", false
	}
	n, ok := doc.Lookup("txnNumber").AsInt64OK()
	if !ok {
		return "", false
	}
	return string(lsid.Value) + "#" + strconv.FormatInt(n, 10), true
}

func isInternalDatabase(db string) bool {
	return db == "admin" || db == "config" || db == "local"
}

// isInternalNamespace reports namespaces that never hold application data.
func isInternalNamespace(ns string) bool {
	db, coll, ok := strings.Cut(ns, ".")
	if !ok || db == "" || coll == "" || isInternalDatabase(db) {
		return true
	}
	return coll == "$cmd" || strings.HasPrefix(coll, "system.")
}
