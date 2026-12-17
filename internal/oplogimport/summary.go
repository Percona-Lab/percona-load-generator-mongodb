package oplogimport

import (
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"
)

// SummaryText is the report as text for a terminal.
func SummaryText(r *Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Oplog workload from %d file(s) (%s): %d entries, %d operations on %d namespace(s), %d transaction(s).\n\n",
		len(r.Files), strings.Join(r.Formats, ", "), r.Entries, r.Operations, len(r.Namespaces), r.Transactions)
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "NAMESPACE\tINSERTS\tUPDATES\tDELETES\tDOCUMENTS TO SEED\tQUERIES\tINDEXES\t")
	for _, n := range r.Namespaces {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t\n", n.Namespace, n.Inserts, n.Updates, n.Deletes, n.DocumentsToSeed, n.Queries, len(n.Indexes))
	}
	tw.Flush()
	s := r.Settings
	fmt.Fprintf(&b, "\nMix: insert %d%%, update %d%%, delete %d%%", s.InsertPercent, s.UpdatePercent, s.DeletePercent)
	if s.UseTransactions {
		fmt.Fprintf(&b, ", transactions %d%% (1 to %d operations each)", s.TransactionPercent, s.MaxTransactionOps)
	}
	b.WriteString(".\n")
	for _, n := range r.Namespaces {
		for _, ix := range n.Indexes {
			if len(ix.Dropped) > 0 {
				fmt.Fprintf(&b, "Index %s on %s: not kept: %s.\n", ix.Name, n.Namespace, strings.Join(ix.Dropped, ", "))
			}
		}
	}
	if d := r.DDL; d != nil {
		fmt.Fprintf(&b, "Schema changes (DDL): %d written to the DDL file", d.Written)
		if d.RefusedTotal > 0 {
			fmt.Fprintf(&b, ", %d not written:\n", d.RefusedTotal)
			for _, x := range d.Refused {
				fmt.Fprintf(&b, "  - %s on %s: %s\n", x.Command, x.Namespace, x.Reason)
			}
			if more := d.RefusedTotal - len(d.Refused); more > 0 {
				fmt.Fprintf(&b, "  - and %d more (see report.json)\n", more)
			}
		} else {
			b.WriteString(".\n")
		}
		if d.NotKept > 0 {
			fmt.Fprintf(&b, "Schema changes beyond the first %d were not kept: %d.\n", maxDDLEntries, d.NotKept)
		}
		for _, o := range d.OptionsNotKept {
			fmt.Fprintf(&b, "DDL %s: not kept.\n", o)
		}
	} else if len(r.DDLNotUsed) > 0 {
		fmt.Fprintf(&b, "Schema changes (DDL) not run: %s.\n", counts(r.DDLNotUsed))
	}
	if len(r.SkippedByReason) > 0 {
		fmt.Fprintf(&b, "Skipped entries: %s.\n", counts(r.SkippedByReason))
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "Warning: %s\n", w)
	}
	fmt.Fprintf(&b, "%s\n", r.Note)
	return b.String()
}

func counts(m map[string]uint64) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s %d", k, m[k])
	}
	return strings.Join(parts, ", ")
}
