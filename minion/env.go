package main

import (
	"os"
	"sort"
	"strings"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// env lists the minion's environment variables: each name and its value,
// by name. Windows keeps a few whose names start with "=" (a drive's working
// directory, "=C:"): they are listed as they are.
func (r *runner) env(t *task) {
	r.sendTable(t, "Environment", envColumns, envRows(os.Environ()))
}

var envColumns = []protocol.TableColumn{textCol("name", "Name"), textCol("value", "Value")}

// envRows are NAME=value pairs as rows, by name (case aside, then as they
// are).
func envRows(vars []string) [][]any {
	rows := make([][]any, 0, len(vars))
	for _, kv := range vars {
		// A name may start with "=" (Windows): its own "=" is not the split.
		i := strings.Index(kv[min(1, len(kv)):], "=")
		if i < 0 {
			rows = append(rows, []any{kv, nil})
			continue
		}
		i += min(1, len(kv))
		rows = append(rows, []any{kv[:i], kv[i+1:]})
	}
	sort.SliceStable(rows, func(a, b int) bool {
		x, y := rows[a][0].(string), rows[b][0].(string)
		if lx, ly := strings.ToLower(x), strings.ToLower(y); lx != ly {
			return lx < ly
		}
		return x < y
	})
	return rows
}
