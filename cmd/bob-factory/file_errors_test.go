package main

import (
	"strings"
	"testing"

	"github.com/logoscore/logos-golang-factory-core/pkg/factorytest"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

func TestFileCommandPostprocessHumanizesErrors(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		args map[string]any
		raw  string
		want string
	}{
		{
			name: "NetShareEnum error 5 without credential",
			cmd:  "ls",
			args: map[string]any{"path": `\\10.10.10.2`},
			raw:  `NetShareEnum \10.10.10.2: error 5`,
			want: `Access denied to \\10.10.10.2 using the session's Windows identity`,
		},
		{
			name: "NetShareEnum errno string with error 5",
			cmd:  "ls",
			args: map[string]any{"path": `\\10.10.10.2`},
			raw:  `NetShareEnum \\10.10.10.2: Access is denied. (error 5)`,
			want: `Access denied to \\10.10.10.2 using the session's Windows identity`,
		},
		{
			name: "NetShareEnum error 53",
			cmd:  "ls",
			args: map[string]any{"path": `\\10.10.10.2`},
			raw:  `NetShareEnum \10.10.10.2: error 53`,
			want: `Cannot reach \\10.10.10.2 on SMB port 445`,
		},
		{
			name: "SMB2 STATUS_LOGON_FAILURE with credential",
			cmd:  "ls",
			args: map[string]any{"path": `\\10.10.10.2\Finance`, "credential": "3b9b2434-7b1f-4e66-925e-505941704d2c"},
			raw:  `response error: STATUS_LOGON_FAILURE`,
			want: `Authentication failed for \\10.10.10.2: invalid username, password, or NTLM hash.`,
		},
		{
			name: "SMB2 STATUS_ACCESS_DENIED with credential",
			cmd:  "download",
			args: map[string]any{"path": `\\10.10.10.2\Finance\budget.txt`, "credential": "3b9b2434-7b1f-4e66-925e-505941704d2c"},
			raw:  `response error: STATUS_ACCESS_DENIED`,
			want: `Access denied to \\10.10.10.2\Finance\budget.txt (the selected credential does not have permission).`,
		},
		{
			name: "SMB2 STATUS_BAD_NETWORK_NAME",
			cmd:  "ls",
			args: map[string]any{"path": `\\10.10.10.2\MissingShare`, "credential": "3b9b2434-7b1f-4e66-925e-505941704d2c"},
			raw:  `response error: STATUS_BAD_NETWORK_NAME`,
			want: `Network share "\\10.10.10.2\MissingShare" was not found on \\10.10.10.2.`,
		},
		{
			name: "TCP 445 connection refused",
			cmd:  "ls",
			args: map[string]any{"path": `\\10.10.10.2`},
			raw:  `dial tcp 10.10.10.2:445: connect: connection refused`,
			want: `Cannot connect to \\10.10.10.2 on SMB port 445 (connection refused).`,
		},
		{
			name: "Local file not found",
			cmd:  "download",
			args: map[string]any{"path": `/etc/does-not-exist`},
			raw:  `open /etc/does-not-exist: no such file or directory`,
			want: `Path not found: /etc/does-not-exist.`,
		},
		{
			name: "Local permission denied",
			cmd:  "rm",
			args: map[string]any{"path": `C:\Windows\System32\drivers\etc\hosts`},
			raw:  `remove C:\Windows\System32\drivers\etc\hosts: Access is denied.`,
			want: `Permission denied: C:\Windows\System32\drivers\etc\hosts.`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := factorytest.Postprocess(t, buildSchema, postprocessors[tc.cmd], nil, protocol.PostprocessRequest{
				Command: tc.cmd,
				Args:    tc.args,
				OS:      "windows",
				Result: protocol.PostprocessInput{
					OK:  false,
					Err: tc.raw,
				},
			})
			if err != nil {
				t.Fatalf("postprocess failed: %v", err)
			}
			if rep.OK {
				t.Fatalf("expected OK=false, got true")
			}
			if !strings.Contains(rep.Err, tc.want) {
				t.Fatalf("got err %q, want substring %q", rep.Err, tc.want)
			}
		})
	}
}

func TestFileCommandPostprocessPassesSuccessThrough(t *testing.T) {
	rep, err := factorytest.Postprocess(t, buildSchema, postprocessors["ls"], nil, protocol.PostprocessRequest{
		Command: "ls",
		Args:    map[string]any{"path": `\\10.10.10.2\Finance`},
		OS:      "windows",
		Result: protocol.PostprocessInput{
			OK: true,
		},
	})
	if err != nil {
		t.Fatalf("postprocess failed: %v", err)
	}
	if !rep.OK || rep.Err != "" || rep.ClearData || len(rep.Data) > 0 {
		t.Fatalf("unexpected reply on pass-through: %+v", rep)
	}
}
