package main

import (
	"encoding/json"
	"testing"

	"github.com/logoscore/logos-golang-factory-core/pkg/factorytest"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

func TestRunScriptPreprocessInlineAndAutoDetect(t *testing.T) {
	rep, err := factorytest.Preprocess(t, buildSchema, preprocessors["run_script"], nil, protocol.PreprocessRequest{
		Command: "run_script",
		OS:      "linux",
		Args: map[string]any{
			"source":      "#!/usr/bin/env python3\nimport sys; print(sys.argv[1])",
			"interpreter": "auto",
			"args":        `"hello world" 42`,
			"timeout":     "15s",
		},
	})
	if err != nil {
		t.Fatalf("preprocess failed: %v", err)
	}
	if rep.Args["program"] != "python3" {
		t.Fatalf("program = %v, want python3", rep.Args["program"])
	}
	argv, ok := rep.Args["argv"].([]string)
	if !ok || len(argv) != 3 || argv[0] != "-" || argv[1] != "hello world" || argv[2] != "42" {
		t.Fatalf("argv = %#v, want [-, hello world, 42]", rep.Args["argv"])
	}
	if rep.Args["timeout"] != "15s" {
		t.Fatalf("timeout = %v, want 15s", rep.Args["timeout"])
	}
	var meta runScriptCtx
	if err := json.Unmarshal(rep.Ctx, &meta); err != nil {
		t.Fatalf("unmarshal ctx: %v", err)
	}
	if meta.Interpreter != "python3" || meta.Program != "python3" {
		t.Fatalf("ctx = %+v", meta)
	}
}

func TestRunScriptPreprocessUploadedFile(t *testing.T) {
	store := factorytest.NewStore(t)
	file := store.File(protocol.NewID(), "check.bash", "text/plain", []byte("echo from-file\n"))

	rep, err := factorytest.Preprocess(t, buildSchema, preprocessors["run_script"], store, protocol.PreprocessRequest{
		Command: "run_script",
		OS:      "linux",
		Args: map[string]any{
			"script":      file.ID,
			"interpreter": "auto",
		},
		Files: map[string]protocol.BuildFile{
			file.ID: file,
		},
	})
	if err != nil {
		t.Fatalf("preprocess failed: %v", err)
	}
	if rep.Args["program"] != "bash" {
		t.Fatalf("program = %v, want bash", rep.Args["program"])
	}
	if rep.Args["stdin"] != "echo from-file\n" {
		t.Fatalf("stdin = %q", rep.Args["stdin"])
	}
}

func TestRunScriptPreprocessRejectsInvalidInputs(t *testing.T) {
	pre := preprocessors["run_script"]

	// Neither script nor source.
	if _, err := factorytest.Preprocess(t, buildSchema, pre, nil, protocol.PreprocessRequest{
		Command: "run_script", OS: "linux", Args: map[string]any{},
	}); err == nil {
		t.Fatal("expected error when neither script nor source is given")
	}

	// Both script and source.
	if _, err := factorytest.Preprocess(t, buildSchema, pre, nil, protocol.PreprocessRequest{
		Command: "run_script", OS: "linux", Args: map[string]any{"script": "f1", "source": "echo hi"},
	}); err == nil {
		t.Fatal("expected error when both script and source are given")
	}

	// cmd on Linux.
	if _, err := factorytest.Preprocess(t, buildSchema, pre, nil, protocol.PreprocessRequest{
		Command: "run_script", OS: "linux", Args: map[string]any{"source": "dir", "interpreter": "cmd"},
	}); err == nil {
		t.Fatal("expected error for cmd on linux")
	}
}

func TestRunScriptPostprocessNormalizeAndAutoParseJSON(t *testing.T) {
	exit0 := int64(0)
	rep, err := factorytest.Postprocess(t, buildSchema, postprocessors["run_script"], nil, protocol.PostprocessRequest{
		Command: "run_script",
		Ctx:     []byte(`{"interpreter":"python3","program":"python3"}`),
		Result: protocol.PostprocessInput{
			OK:   true,
			Exit: &exit0,
			Out:  []byte("\x1b[32m{\"host\":\"box1\",\"ok\":true}\x1b[0m\r\n"),
		},
	})
	if err != nil {
		t.Fatalf("postprocess failed: %v", err)
	}
	if !rep.OK {
		t.Fatal("expected OK=true")
	}
	if string(rep.Out) != "{\"host\":\"box1\",\"ok\":true}\n" {
		t.Fatalf("Out = %q", rep.Out)
	}
	if string(rep.Data) != `{"host":"box1","ok":true}` {
		t.Fatalf("Data = %s", rep.Data)
	}
}

func TestRunScriptPostprocessExit127Message(t *testing.T) {
	exit127 := int64(127)
	rep, err := factorytest.Postprocess(t, buildSchema, postprocessors["run_script"], nil, protocol.PostprocessRequest{
		Command: "run_script",
		Ctx:     []byte(`{"interpreter":"python3","program":"python3"}`),
		Result: protocol.PostprocessInput{
			OK:   true,
			Exit: &exit127,
		},
	})
	if err != nil {
		t.Fatalf("postprocess failed: %v", err)
	}
	if rep.Err != "python3 exited with status 127 (command not found)" {
		t.Fatalf("Err = %q", rep.Err)
	}
}
