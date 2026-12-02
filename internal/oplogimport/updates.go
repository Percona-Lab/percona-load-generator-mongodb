package oplogimport

import (
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// change is what one update entry does: the paths it sets (with their
// values, for the field statistics) and unsets, or a whole replacement.
type change struct {
	sets        []setPath
	unsets      [][]seg
	replacement bson.Raw
}

type setPath struct {
	path []seg
	v    bson.RawValue
}

func splitPath(p string) []string { return strings.Split(p, ".") }

// parseUpdate reads an update entry's o: a $v:2 diff, $v:1 operators
// ($set/$unset), or a replacement document.
func (t *tree) parseUpdate(o bson.Raw) change {
	var ch change
	if v, ok := o.Lookup("$v").AsInt64OK(); ok && v == 2 {
		if diff, ok := o.Lookup("diff").DocumentOK(); ok {
			t.parseDiff(diff, nil, &ch)
		}
		return ch
	}
	elems, err := o.Elements()
	if err != nil || len(elems) == 0 {
		return ch
	}
	operators := false
	for _, e := range elems {
		if strings.HasPrefix(e.Key(), "$") {
			operators = true
			break
		}
	}
	if !operators {
		ch.replacement = o
		return ch
	}
	for _, e := range elems {
		doc, ok := e.Value().DocumentOK()
		if !ok {
			continue
		}
		fields, err := doc.Elements()
		if err != nil {
			continue
		}
		switch e.Key() {
		case "$set":
			for _, f := range fields {
				ch.sets = append(ch.sets, setPath{path: t.fieldPath(f.Key()), v: f.Value()})
			}
		case "$unset":
			for _, f := range fields {
				ch.unsets = append(ch.unsets, t.fieldPath(f.Key()))
			}
		}
	}
	return ch
}

// parseDiff reads a $v:2 document diff: u (updated fields), i (inserted
// fields), d (deleted fields), and s<field> sub-diffs. An array sub-diff has
// a:true, u<index> values, s<index> sub-diffs, and l (new length; a
// truncation, which has no $set/$unset form and is ignored).
func (t *tree) parseDiff(diff bson.Raw, prefix []seg, ch *change) {
	elems, err := diff.Elements()
	if err != nil {
		return
	}
	at := func(s seg) []seg {
		p := make([]seg, len(prefix), len(prefix)+1)
		copy(p, prefix)
		return append(p, s)
	}
	for _, e := range elems {
		key := e.Key()
		switch {
		case key == "u" || key == "i":
			if doc, ok := e.Value().DocumentOK(); ok {
				fields, _ := doc.Elements()
				for _, f := range fields {
					ch.sets = append(ch.sets, setPath{path: at(seg{key: f.Key(), index: -1}), v: f.Value()})
				}
			}
		case key == "d":
			if doc, ok := e.Value().DocumentOK(); ok {
				fields, _ := doc.Elements()
				for _, f := range fields {
					ch.unsets = append(ch.unsets, at(seg{key: f.Key(), index: -1}))
				}
			}
		case strings.HasPrefix(key, "s") && len(key) > 1:
			sub, ok := e.Value().DocumentOK()
			if !ok {
				continue
			}
			field := at(seg{key: key[1:], index: -1})
			if isArray, _ := sub.Lookup("a").BooleanOK(); isArray {
				t.parseArrayDiff(sub, field, ch)
			} else {
				t.parseDiff(sub, field, ch)
			}
		}
	}
}

func (t *tree) parseArrayDiff(diff bson.Raw, prefix []seg, ch *change) {
	elems, err := diff.Elements()
	if err != nil {
		return
	}
	for _, e := range elems {
		key := e.Key()
		if len(key) < 2 || (key[0] != 'u' && key[0] != 's') {
			continue
		}
		idx, err := strconv.Atoi(key[1:])
		if err != nil || idx < 0 {
			continue
		}
		p := make([]seg, len(prefix), len(prefix)+1)
		copy(p, prefix)
		p = append(p, seg{index: idx})
		if key[0] == 'u' {
			ch.sets = append(ch.sets, setPath{path: p, v: e.Value()})
			continue
		}
		sub, ok := e.Value().DocumentOK()
		if !ok {
			continue
		}
		if isArray, _ := sub.Lookup("a").BooleanOK(); isArray {
			t.parseArrayDiff(sub, p, ch)
		} else {
			t.parseDiff(sub, p, ch)
		}
	}
}
