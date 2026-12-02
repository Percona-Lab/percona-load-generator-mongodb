package oplogimport

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/schemainfer"
	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/workloadrec"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Input formats.
const (
	FormatBSON = "bson"
	FormatJSON = "json"
)

// MaxEntryBytes bounds one oplog entry (MongoDB documents are at most 16 MiB).
const MaxEntryBytes = 64 << 20

// readEntries streams the oplog entries of r, which may be gzip or zstd
// compressed: BSON (mongodump of local.oplog.rs) or Extended JSON (NDJSON or
// one JSON array; mongoexport, bsondump). fn gets each entry; entries that
// are not valid Extended JSON call bad instead. Each entry owns its bytes.
func readEntries(r io.Reader, fn func(bson.Raw) error, bad func()) (string, error) {
	content, release, err := workloadrec.Decompress(r)
	if err != nil {
		return "", err
	}
	defer release()
	br := bufio.NewReaderSize(content, 1<<20)
	head, _ := br.Peek(4)
	if len(head) == 4 && isBSONLength(head) {
		return FormatBSON, readBSON(br, fn)
	}
	return FormatJSON, schemainfer.ForEachEntry(br, func(b []byte, _ int) error {
		var d bson.D
		if err := bson.UnmarshalExtJSON(b, false, &d); err != nil {
			bad()
			return nil
		}
		raw, err := bson.Marshal(d)
		if err != nil {
			bad()
			return nil
		}
		return fn(raw)
	})
}

// isBSONLength reports whether head starts with a plausible BSON document
// length. JSON text never does: its first bytes are printable or whitespace,
// which as a little-endian length is far above MaxEntryBytes.
func isBSONLength(head []byte) bool {
	n := int64(binary.LittleEndian.Uint32(head))
	return n >= 5 && n <= MaxEntryBytes
}

func readBSON(br *bufio.Reader, fn func(bson.Raw) error) error {
	var lenBuf [4]byte
	for i := 1; ; i++ {
		if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("BSON entry %d: truncated length", i)
		}
		n := int64(binary.LittleEndian.Uint32(lenBuf[:]))
		if n < 5 || n > MaxEntryBytes {
			return fmt.Errorf("BSON entry %d: invalid length %d", i, n)
		}
		doc := make([]byte, n)
		copy(doc, lenBuf[:])
		if _, err := io.ReadFull(br, doc[4:]); err != nil {
			return fmt.Errorf("BSON entry %d: truncated document", i)
		}
		raw := bson.Raw(doc)
		if err := raw.Validate(); err != nil {
			return fmt.Errorf("BSON entry %d: %w", i, err)
		}
		if err := fn(raw); err != nil {
			return err
		}
	}
}
