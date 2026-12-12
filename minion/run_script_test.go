//go:build unix

package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

func TestRunScriptStdinAndArgs(t *testing.T) {
	r := newRunner(description{Ops: []uint64{opRunScript}}, &schedule{interval: time.Second})
	id := bytes.Repeat([]byte{0x40}, 16)
	r.start(protocol.TaskItem{
		T:    protocol.ItemTask,
		Task: id,
		Cmd:  opRunScript,
		Args: protocol.Args{
			runScriptProgram: "/bin/sh",
			runScriptArgv:    []any{"-s", "--", "alpha", "beta"},
			runScriptStdin:   `printf '{"a":"%s","b":"%s"}\n' "$1" "$2"`,
			runScriptTimeout: uint64((5 * time.Second).Milliseconds()),
		},
	})

	task := waitEnd(t, r, 5*time.Second)
	if !task.ok {
		t.Fatalf("expected ok=true, got err=%q", task.err)
	}
	if task.exit == nil || *task.exit != 0 {
		t.Fatalf("expected exit=0, got %v", task.exit)
	}
	if got := strings.TrimSpace(string(task.out)); got != `{"a":"alpha","b":"beta"}` {
		t.Fatalf("output = %q, want %q", got, `{"a":"alpha","b":"beta"}`)
	}
}
