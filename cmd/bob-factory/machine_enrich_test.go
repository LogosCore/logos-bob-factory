package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/logoscore/logos-golang-factory-core/pkg/factory"
	"github.com/logoscore/logos-golang-factory-core/pkg/factorytest"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

func TestPostprocessIfacesRoutesAndLogonsEnrichMachine(t *testing.T) {
	store := factorytest.NewStore(t)

	var calls []factory.MachineEnrichment
	store.OnGraphQL(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Variables struct {
				SessionID string                    `json:"sessionId"`
				Input     factory.MachineEnrichment `json:"input"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode graphql request: %v", err)
		}
		calls = append(calls, body.Variables.Input)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"enrichSessionMachine": map[string]any{
					"id":       "m-1",
					"rev":      2,
					"hostname": "box1",
					"os":       "linux",
				},
			},
		})
	})

	// 1. ifaces: drops loopback/link-local, sends real CIDR interfaces, passes result untouched.
	ifacesData, _ := json.Marshal(protocol.Table{
		Title: "Network interfaces",
		Columns: []protocol.TableColumn{
			{Key: "name", Type: protocol.FieldString},
			{Key: "index", Type: protocol.FieldInt},
			{Key: "mac", Type: protocol.FieldString},
			{Key: "addresses", Type: protocol.FieldString},
		},
		Rows: [][]any{
			{"lo", 1, nil, "127.0.0.1/8, ::1/128"},
			{"eth0", 2, "aa:bb:cc:dd:ee:ff", "10.0.5.12/24, fe80::1/64"},
		},
	})
	rep, err := factorytest.Postprocess(t, buildSchema, postprocessors["ifaces"], store, protocol.PostprocessRequest{
		Command:   "ifaces",
		APIToken:  "lgf_test",
		APIScopes: []string{protocol.ScopeMachinesRead, protocol.ScopeMachinesWrite},
		Result:    protocol.PostprocessInput{OK: true, Data: ifacesData},
	})
	if err != nil || !rep.OK {
		t.Fatalf("ifaces postprocess: rep=%+v err=%v", rep, err)
	}
	if len(calls) != 1 || len(calls[0].Interfaces) != 1 || calls[0].Interfaces[0].Name != "eth0" ||
		len(calls[0].Interfaces[0].Addresses) != 1 || calls[0].Interfaces[0].Addresses[0] != "10.0.5.12/24" {
		t.Fatalf("unexpected ifaces enrichment calls: %+v", calls)
	}

	// 2. routes: skips on-link (nil gateway), forwards gatewayed routes.
	routesData, _ := json.Marshal(protocol.Table{
		Title: "Routes",
		Columns: []protocol.TableColumn{
			{Key: "destination", Type: protocol.FieldString},
			{Key: "gateway", Type: protocol.FieldString},
			{Key: "interface", Type: protocol.FieldString},
		},
		Rows: [][]any{
			{"10.0.5.0/24", nil, "eth0"},
			{"0.0.0.0/0", "10.0.5.1", "eth0"},
		},
	})
	rep, err = factorytest.Postprocess(t, buildSchema, postprocessors["routes"], store, protocol.PostprocessRequest{
		Command:   "routes",
		APIToken:  "lgf_test",
		APIScopes: []string{protocol.ScopeMachinesRead, protocol.ScopeMachinesWrite},
		Result:    protocol.PostprocessInput{OK: true, Data: routesData},
	})
	if err != nil || !rep.OK {
		t.Fatalf("routes postprocess: rep=%+v err=%v", rep, err)
	}
	if len(calls) != 2 || len(calls[1].Routes) != 1 || calls[1].Routes[0].Gateway != "10.0.5.1" {
		t.Fatalf("unexpected routes enrichment calls: %+v", calls)
	}

	// 3. logons: unpacks Windows "CLIENT (IP)" and Linux "user@host" + "3 (pts/0)", collapses duplicate sessions keeping newest timestamp.
	logonsData, _ := json.Marshal(protocol.Table{
		Title: "Logons",
		Columns: []protocol.TableColumn{
			{Key: "user", Type: protocol.FieldString},
			{Key: "session", Type: protocol.FieldString},
			{Key: "from", Type: protocol.FieldString},
			{Key: "started", Type: protocol.FieldDatetime},
		},
		Rows: [][]any{
			{"CORP\\admin", "2 (RDP-Tcp#0)", "WS-ADMIN (10.10.5.4)", int64(1798740000)},
			{"alice", "3 (pts/0)", "ops@10.0.1.50", int64(1798740000)},
			{"alice", "5 (pts/2)", "10.0.1.50", int64(1798743600)},
		},
	})
	rep, err = factorytest.Postprocess(t, buildSchema, postprocessors["logons"], store, protocol.PostprocessRequest{
		Command:   "logons",
		APIToken:  "lgf_test",
		APIScopes: []string{protocol.ScopeMachinesRead, protocol.ScopeMachinesWrite},
		Result:    protocol.PostprocessInput{OK: true, Data: logonsData},
	})
	if err != nil || !rep.OK {
		t.Fatalf("logons postprocess: rep=%+v err=%v", rep, err)
	}
	if len(calls) != 3 || len(calls[2].Logins) != 2 {
		t.Fatalf("unexpected logons enrichment calls: %+v", calls)
	}
	win := calls[2].Logins[0]
	if win.User != `CORP\admin` || win.From != "10.10.5.4" || win.TTY != "RDP-Tcp#0" || win.Count != 1 {
		t.Fatalf("unexpected Windows logon mapping: %+v", win)
	}
	lin := calls[2].Logins[1]
	if lin.User != "alice" || lin.From != "10.0.1.50" || lin.TTY != "pts/2" || lin.Count != 2 {
		t.Fatalf("unexpected collapsed Linux logon mapping: %+v", lin)
	}

	// 4. Read-only agent token without machines:write skips enrichment without failing task.
	rep, err = factorytest.Postprocess(t, buildSchema, postprocessors["ifaces"], store, protocol.PostprocessRequest{
		Command: "ifaces",
		Result:  protocol.PostprocessInput{OK: true, Data: ifacesData},
	})
	if err != nil || !rep.OK || len(calls) != 3 {
		t.Fatalf("expected read-only call to skip enrichment cleanly, rep=%+v err=%v calls=%d", rep, err, len(calls))
	}
}
