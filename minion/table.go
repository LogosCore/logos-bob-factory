package main

import (
	"github.com/logoscore/logos-golang-protocol/protocol"
)

// A command whose result is a table (docs: contracts/task-results-and-actions,
// table) sends its columns, and its title, on its first part, and its rows
// in parts that keep within half a message, as a process list does; core
// joins them, searches, sorts and pages them for the view.

// sendTable sends rows under cols as the task's data, then ends it.
func (r *runner) sendTable(t *task, title string, cols []protocol.TableColumn, rows [][]any) {
	r.mu.Lock()
	budget := r.perMessageLocked() / 2
	r.mu.Unlock()
	for _, part := range tableParts(title, cols, rows, budget) {
		r.write(t, nil, part)
	}
	r.end(t, true, nil, "")
}

// tableParts are the rows in parts of at most budget bytes each (one row at
// least, so a part always moves on: its text cut to half a part), the
// first with the title and columns; one part, with none, when there are no
// rows.
func tableParts(title string, cols []protocol.TableColumn, rows [][]any, budget int) []protocol.Table {
	parts := []protocol.Table{{Title: title, Columns: cols}}
	used := 16
	if b, err := protocol.WireResultData(parts[0]); err == nil {
		used = len(b)
	}
	for _, row := range rows {
		row = fitRow(row, min(budget/2, protocol.MaxTableCellText))
		size := 64
		if b, err := protocol.WireResultData(protocol.Table{Rows: [][]any{row}}); err == nil {
			size = len(b)
		}
		last := &parts[len(parts)-1]
		if len(last.Rows) > 0 && used+size > budget {
			parts = append(parts, protocol.Table{})
			last, used = &parts[len(parts)-1], 16
		}
		last.Rows = append(last.Rows, row)
		used += size
	}
	return parts
}

// fitRow is row with each text cell cut to n bytes at most.
func fitRow(row []any, n int) []any {
	out := make([]any, len(row))
	for i, c := range row {
		if s, ok := c.(string); ok {
			c = cutLine(s, n)
		}
		out[i] = c
	}
	return out
}

// textCol and intCol are a table's columns of text and of integers.
func textCol(key, label string) protocol.TableColumn {
	return protocol.TableColumn{Key: key, Label: label, Type: protocol.FieldString}
}

func intCol(key, label string) protocol.TableColumn {
	return protocol.TableColumn{Key: key, Label: label, Type: protocol.FieldInt}
}

// orNil is v, or nil (an empty cell) for its zero value.
func orNil[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}
