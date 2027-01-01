package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/logoscore/logos-golang-factory-core/pkg/factory"
	"github.com/logoscore/logos-golang-factory-core/pkg/factorytest"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

func captureMachineEnrichments(t *testing.T) (*factorytest.Store, *[]factory.MachineEnrichment) {
	t.Helper()
	store := factorytest.NewStore(t)
	var calls []factory.MachineEnrichment
	store.OnGraphQL(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Variables struct {
				Input factory.MachineEnrichment `json:"input"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode graphql request: %v", err)
		}
		calls = append(calls, body.Variables.Input)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"enrichSessionMachine": map[string]any{"id": "m-1", "rev": 1},
			},
		})
	})
	return store, &calls
}

func TestShellPostprocessEnrichesNormalizedRawText(t *testing.T) {
	store, calls := captureMachineEnrichments(t)
	out := []byte("\x1b[32m2: eth0: <BROADCAST,UP>\x1b[0m\r\n    inet 10.0.5.12/24\r\n")
	rep, err := factorytest.Postprocess(t, buildSchema, postprocessors["shell"], store, protocol.PostprocessRequest{
		Command:   "shell",
		Args:      map[string]any{"command": "ip a", "enrich_machine": true},
		APIToken:  "lgf_test",
		APIScopes: []string{protocol.ScopeMachinesWrite},
		Result:    protocol.PostprocessInput{OK: true, Out: out},
	})
	if err != nil || !rep.OK {
		t.Fatalf("shell postprocess: rep=%+v err=%v", rep, err)
	}
	if len(rep.Out) != 0 {
		t.Fatalf("shell output was replaced: %q", rep.Out)
	}
	want := "2: eth0: <BROADCAST,UP>\n    inet 10.0.5.12/24\n"
	if len(*calls) != 1 || (*calls)[0].RawText != want {
		t.Fatalf("unexpected enrichment calls: %+v", *calls)
	}
}

func TestShellPostprocessEnrichmentIsOptInAndScoped(t *testing.T) {
	store, calls := captureMachineEnrichments(t)
	tests := []struct {
		name  string
		args  map[string]any
		token string
		scope []string
		ok    bool
	}{
		{name: "disabled", args: map[string]any{"command": "ip a"}, ok: true},
		{name: "missing scope", args: map[string]any{"command": "ip a", "enrich_machine": true}, ok: true},
		{name: "failed task", args: map[string]any{"command": "ip a", "enrich_machine": true}, token: "lgf_test", scope: []string{protocol.ScopeMachinesWrite}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := protocol.PostprocessInput{OK: tc.ok, Out: []byte("2: eth0: <BROADCAST,UP>\n")}
			if !tc.ok {
				result.Err = "command failed"
			}
			rep, err := factorytest.Postprocess(t, buildSchema, postprocessors["shell"], store, protocol.PostprocessRequest{
				Command:   "shell",
				Args:      tc.args,
				APIToken:  tc.token,
				APIScopes: tc.scope,
				Result:    result,
			})
			if err != nil || rep.OK != tc.ok {
				t.Fatalf("shell postprocess: rep=%+v err=%v", rep, err)
			}
		})
	}
	if len(*calls) != 0 {
		t.Fatalf("unexpected enrichment calls: %+v", *calls)
	}
}

func TestRunScriptPostprocessRawTextEnrichment(t *testing.T) {
	store, calls := captureMachineEnrichments(t)
	out := []byte("default via 10.0.5.1 dev eth0\r\n")
	rep, err := factorytest.Postprocess(t, buildSchema, postprocessors["run_script"], store, protocol.PostprocessRequest{
		Command:   "run_script",
		Args:      map[string]any{"source": "ip ro", "enrich_machine": true},
		APIToken:  "lgf_test",
		APIScopes: []string{protocol.ScopeMachinesWrite},
		Result:    protocol.PostprocessInput{OK: true, Out: out},
	})
	if err != nil || !rep.OK {
		t.Fatalf("run_script postprocess: rep=%+v err=%v", rep, err)
	}
	if len(*calls) != 1 || (*calls)[0].RawText != "default via 10.0.5.1 dev eth0\n" {
		t.Fatalf("unexpected enrichment calls: %+v", *calls)
	}
}

func TestRunScriptPostprocessStructuredMachineEnrichment(t *testing.T) {
	store, calls := captureMachineEnrichments(t)
	out := []byte(`{"host":"box1","machine_enrichment":{"hostname":"box1","os":"linux","interfaces":[{"name":"eth0","mac":"aa:bb:cc:dd:ee:ff","addresses":["10.0.5.12/24"]}],"routes":[{"destination":"0.0.0.0/0","gateway":"10.0.5.1","interface":"eth0"}],"logins":[{"user":"alice","from":"10.0.1.50","count":2}]}}` + "\r\n")
	rep, err := factorytest.Postprocess(t, buildSchema, postprocessors["run_script"], store, protocol.PostprocessRequest{
		Command:   "run_script",
		Args:      map[string]any{"source": "recon", "enrich_machine": true},
		APIToken:  "lgf_test",
		APIScopes: []string{protocol.ScopeMachinesWrite},
		Result:    protocol.PostprocessInput{OK: true, Out: out},
	})
	if err != nil || !rep.OK {
		t.Fatalf("run_script postprocess: rep=%+v err=%v", rep, err)
	}
	if string(rep.Out) != string(out[:len(out)-2])+"\n" {
		t.Fatalf("Out = %q", rep.Out)
	}
	if string(rep.Data) != string(out[:len(out)-2]) {
		t.Fatalf("Data = %s", rep.Data)
	}
	if len(*calls) != 1 {
		t.Fatalf("unexpected enrichment calls: %+v", *calls)
	}
	got := (*calls)[0]
	if got.Hostname != "box1" || got.OS != "linux" || len(got.Interfaces) != 1 || len(got.Routes) != 1 || len(got.Logins) != 1 {
		t.Fatalf("unexpected structured enrichment: %+v", got)
	}
	if got.Interfaces[0].Addresses[0] != "10.0.5.12/24" || got.Routes[0].Gateway != "10.0.5.1" || got.Logins[0].Count != 2 {
		t.Fatalf("unexpected structured enrichment details: %+v", got)
	}
	if got.RawText != string(out[:len(out)-2])+"\n" {
		t.Fatalf("RawText = %q", got.RawText)
	}
}

func TestRunScriptStructuredEnrichmentIsOptIn(t *testing.T) {
	store, calls := captureMachineEnrichments(t)
	out := []byte(`{"machine_enrichment":{"hostname":"box1"}}`)
	rep, err := factorytest.Postprocess(t, buildSchema, postprocessors["run_script"], store, protocol.PostprocessRequest{
		Command: "run_script",
		Args:    map[string]any{"source": "recon"},
		Result:  protocol.PostprocessInput{OK: true, Out: out},
	})
	if err != nil || !rep.OK || string(rep.Data) != string(out) {
		t.Fatalf("run_script postprocess: rep=%+v err=%v", rep, err)
	}
	if len(*calls) != 0 {
		t.Fatalf("unexpected enrichment calls: %+v", *calls)
	}
}

func TestShellEnrichmentFlagStaysOutOfWireArgs(t *testing.T) {
	rep, err := factorytest.Preprocess(t, buildSchema, preprocessors["shell"], nil, protocol.PreprocessRequest{
		Command: "shell",
		Args:    map[string]any{"command": "ip a", "timeout": "30s", "enrich_machine": true},
	})
	if err != nil {
		t.Fatalf("shell preprocess: %v", err)
	}
	if len(rep.Args) != 2 || rep.Args["command"] != "ip a" || rep.Args["timeout"] != "30s" {
		t.Fatalf("wire args = %#v, want command and timeout only", rep.Args)
	}
}
