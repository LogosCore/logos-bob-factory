package main

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"debug/pe"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/logoscore/logos-golang-factory-core/pkg/factorytest"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

// TestBuildDummyMinion runs BOB's builder in process, through the same checks
// and job as under factory.Run.
func TestBuildDummyMinion(t *testing.T) {
	t.Parallel()
	st := factorytest.NewStore(t)
	var (
		scMu     sync.Mutex
		sidecars = map[string][]byte{}
	)
	scSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		key := r.Header.Get(protocol.HeaderSidecarKey)
		if key == "" {
			http.Error(w, "missing sidecar key", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		scMu.Lock()
		sidecars[key] = body
		scMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(scSrv.Close)

	badge := st.File("badge-1", "badge.png", "image/png", []byte("\x89PNG fake"))
	req := coreRequest(t)
	req.Artifact = protocol.ArtifactUpload{} // filled in by Build
	req.Sidecars = &protocol.ArtifactUpload{
		UploadURL: scSrv.URL + "/sidecars/" + req.BuildID,
		MaxSize:   factorytest.MaxArtifactSize,
	}
	req.Files = map[string]protocol.BuildFile{badge.ID: badge}
	req.Values["badge"] = badge.ID
	// The exit codes core drew for the build: through factory-core's check of
	// the request, into the minion.
	req.ErrorCodes = []protocol.BuildErrorCode{{Code: 3, ExitCode: 201}, {Code: 4, ExitCode: 87}, {Code: 5, ExitCode: 14}}

	needGo(t)
	out := factorytest.Run(t, buildSchema, &bob{minionSrc: testMinionSrc}, st, req)
	res := out.Result
	if res.Status != protocol.BuildSucceeded || res.Artifact.Filename != "bob-5b0c4f6e.bin" ||
		res.Artifact.MediaType != "application/x-executable" {
		t.Fatalf("result %+v (error %+v, log %s)", res, res.Error, res.Log)
	}
	sc, ok := res.Sidecars["link.map"]
	if !ok {
		t.Fatalf("expected link.map sidecar in linux-elf result, got %+v", res.Sidecars)
	}
	scMu.Lock()
	mapBytes := sidecars["link.map"]
	scMu.Unlock()
	sum := sha256.Sum256(mapBytes)
	if sc.Filename != "bob-5b0c4f6e.map" || sc.MediaType != "text/plain; charset=utf-8" ||
		sc.Size != int64(len(mapBytes)) || sc.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("unexpected linux-elf link.map sidecar descriptor: %+v", sc)
	}
	mapText := string(mapBytes)
	for _, want := range []string{
		"Module:      bob-5b0c4f6e.bin",
		"Format:      ELF",
		"Machine:     x86-64 (EM_X86_64)",
		".text",
		".gopclntab",
		"main.main",
	} {
		if !strings.Contains(mapText, want) {
			t.Errorf("linux-elf link.map missing %q", want)
		}
	}
	if res.Artifact.Format != protocol.FormatELF || res.Artifact.Platform != "linux/amd64" {
		t.Fatalf("artifact format/platform = %q/%q, want elf/linux/amd64", res.Artifact.Format, res.Artifact.Platform)
	}
	if wantTraits := []string{protocol.TraitStatic, protocol.TraitConsole, "badged"}; !slices.Equal(res.Artifact.Traits, wantTraits) {
		t.Fatalf("artifact traits = %v, want %v", res.Artifact.Traits, wantTraits)
	}
	token, _ := res.Artifact.Metadata["build_token"].(string)
	if res.Artifact.Metadata["go_version"] != runtime.Version() ||
		res.Artifact.Metadata["badge_sha256"] != badge.SHA256 ||
		res.Artifact.Metadata["invocation"] != "./bob-5b0c4f6e.bin describe" ||
		len(token) != 32 {
		t.Fatalf("unexpected artifact metadata: %#v", res.Artifact.Metadata)
	}
	if strings.Contains(res.Log, token) {
		t.Fatalf("secret build_token leaked into build log")
	}
	if _, err := elf.NewFile(bytes.NewReader(out.Artifact)); err != nil {
		t.Fatalf("artifact is no ELF: %v", err)
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return // cannot run it here
	}
	// The binary carries core's config as it came.
	if printed := run(t, out.Artifact); !bytes.Equal(printed, req.MinionConfig) {
		t.Fatalf("the binary printed %x, core's config is %x", printed, req.MinionConfig)
	}
	if bytes.Contains(out.Artifact, []byte(badge.URL)) || !strings.Contains(res.Log, "dummy minion of build 5b0c4f6e") ||
		!strings.Contains(res.Log, "exit codes of its own: 3→201, 4→87, 5→14") {
		t.Fatalf("a link in the artifact, or the log: %s", res.Log)
	}
	// The plan core got, and the step the build reported last.
	if ids := stepIDs(out.Steps); ids != "badge compile upload" {
		t.Fatalf("plan %s", ids)
	}
	if n := len(out.Progress); n == 0 || out.Progress[n-1].Step != "upload" {
		t.Fatalf("progress %+v", out.Progress)
	}
	// The live log: every line under the step BOB was on.
	for step, want := range map[string][]string{
		"badge":   {"badge badge.png: 9 bytes, image/png", "badge checked"},
		"compile": {"dummy minion of build 5b0c4f6e", "exit codes of its own: 3→201", "$ GOOS=linux GOARCH=amd64", "compiled a "},
		"upload":  {"uploading bob-5b0c4f6e.bin: ", "uploaded bob-5b0c4f6e.bin"},
	} {
		for _, w := range want {
			if !logged(out.Log, step, w) {
				t.Errorf("no %q in step %s; the log:\n%s", w, step, logLines(out.Log))
			}
		}
	}
}

// logged reports whether a line of the live log in step has text.
func logged(lines []protocol.BuildLogLine, step, text string) bool {
	return slices.ContainsFunc(lines, func(l protocol.BuildLogLine) bool { return l.Step == step && strings.Contains(l.Text, text) })
}

func logLines(lines []protocol.BuildLogLine) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.Step + ": " + l.Text + "\n")
	}
	return b.String()
}

// A windows-exe build is the same minion compiled for Windows: an .exe,
// accompanied by a link.map sidecar containing its PE sections and linked Go
// function table.
func TestBuildWindowsMinion(t *testing.T) {
	t.Parallel()
	st := factorytest.NewStore(t)

	var (
		scMu     sync.Mutex
		sidecars = map[string][]byte{}
	)
	scSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		key := r.Header.Get(protocol.HeaderSidecarKey)
		if key == "" {
			http.Error(w, "missing sidecar key", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		scMu.Lock()
		sidecars[key] = body
		scMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(scSrv.Close)

	req := coreRequest(t)
	req.Artifact = protocol.ArtifactUpload{}
	req.Sidecars = &protocol.ArtifactUpload{
		UploadURL: scSrv.URL + "/sidecars/" + req.BuildID,
		MaxSize:   factorytest.MaxArtifactSize,
	}
	req.Target, req.Platform = "windows-exe", "windows/amd64"
	delete(req.Values, "badge")
	req.Files = nil

	needGo(t)
	out := factorytest.Run(t, buildSchema, &bob{minionSrc: testMinionSrc}, st, req)
	res := out.Result
	if res.Status != protocol.BuildSucceeded || res.Artifact.Filename != "bob-5b0c4f6e.exe" ||
		res.Artifact.MediaType != "application/vnd.microsoft.portable-executable" {
		t.Fatalf("result %+v (error %+v, log %s)", res, res.Error, res.Log)
	}
	f, err := pe.NewFile(bytes.NewReader(out.Artifact))
	if err != nil || f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
		t.Fatalf("artifact is no amd64 PE: %v", err)
	}
	_ = f.Close()
	if !strings.Contains(res.Log, "GOOS=windows GOARCH=amd64") {
		t.Fatalf("log: %s", res.Log)
	}

	sc, ok := res.Sidecars["link.map"]
	if !ok {
		t.Fatalf("expected link.map sidecar in result, got %+v", res.Sidecars)
	}
	scMu.Lock()
	mapBytes := sidecars["link.map"]
	scMu.Unlock()
	sum := sha256.Sum256(mapBytes)
	if sc.Filename != "bob-5b0c4f6e.map" || sc.MediaType != "text/plain; charset=utf-8" ||
		sc.Size != int64(len(mapBytes)) || sc.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("unexpected link.map sidecar descriptor: %+v (uploaded %d bytes)", sc, len(mapBytes))
	}
	mapText := string(mapBytes)
	for _, want := range []string{
		"Module:      bob-5b0c4f6e.exe",
		"Machine:     x64 (IMAGE_FILE_MACHINE_AMD64)",
		"Sections:",
		".text",
		".rdata",
		"main.main",
		"runtime.",
	} {
		if !strings.Contains(mapText, want) {
			t.Errorf("link.map missing %q", want)
		}
	}
	for _, want := range []string{
		"uploading sidecar link.map (bob-5b0c4f6e.map):",
		"uploaded sidecar link.map (bob-5b0c4f6e.map)",
	} {
		if !logged(out.Log, "upload", want) {
			t.Errorf("no %q in upload step log:\n%s", want, logLines(out.Log))
		}
	}
}

func TestPlanFollowsTheBuild(t *testing.T) {
	b := &bob{}
	if ids := stepIDs(b.Steps(noBadgeRequest(t))); ids != "compile upload" {
		t.Errorf("no badge: %s", ids)
	}
	withBadge := noBadgeRequest(t)
	withBadge.Values["badge"] = "badge-1"
	if ids := stepIDs(b.Steps(withBadge)); ids != "badge compile upload" {
		t.Errorf("a badge: %s", ids)
	}
	if err := protocol.ValidateBuildSteps(b.Steps(withBadge)); err != nil {
		t.Errorf("an invalid plan: %v", err)
	}
}

func stepIDs(steps []protocol.BuildStep) string {
	ids := make([]string, len(steps))
	for i, s := range steps {
		ids[i] = s.ID
	}
	return strings.Join(ids, " ")
}

func TestBuildRefusesAWrongBadge(t *testing.T) {
	st := factorytest.NewStore(t)
	badge := st.File("badge-1", "badge.png", "image/png", []byte("\x89PNG fake"))
	badge.Size++ // the download will not check out
	req := coreRequest(t)
	req.Artifact = protocol.ArtifactUpload{}
	req.Files = map[string]protocol.BuildFile{badge.ID: badge}
	req.Values["badge"] = badge.ID

	out := factorytest.Run(t, buildSchema, &bob{}, st, req)
	if res := out.Result; res.Status != protocol.BuildFailed || res.Error.Code != "badge_unreadable" || out.Artifact != nil {
		t.Fatalf("result %+v (error %+v)", res, res.Error)
	}
	if !logged(out.Log, "badge", "the badge does not read") {
		t.Fatalf("the log:\n%s", logLines(out.Log))
	}
}

// noBadgeRequest is a request without a badge, for builds that need no files.
func noBadgeRequest(t *testing.T) protocol.BuildRequest {
	t.Helper()
	req := coreRequest(t)
	req.Artifact = protocol.ArtifactUpload{}
	req.Files = nil
	delete(req.Values, "badge")
	return req
}

// The HTTP channel's version 4: a url-based connection builds as a version 3
// one; a factory-based one, whose addresses the factory is to decide, fails
// the build, as BOB decides none.
func TestBuildFactoryBasedHTTP(t *testing.T) {
	v4 := func(params map[string]any) protocol.BuildRequest {
		req := coreRequest(t)
		req.Connections[0].Endpoint.Channel.SchemaVersion = 4
		req.Connections[0].Endpoint.Params = params
		req, err := withConfig(req)
		if err != nil {
			t.Fatalf("the request's minion config: %v", err)
		}
		if p := protocol.ValidateBuildRequest(buildSchema, req); p != nil {
			t.Fatalf("a version 4 request core would send does not fit BOB's schema: %v", p)
		}
		// As noBadgeRequest: no file to fetch, and factorytest's own links.
		req.Artifact, req.Files = protocol.ArtifactUpload{}, nil
		delete(req.Values, "badge")
		return req
	}
	if name, ok := factoryBased(v4(map[string]any{"mode": "url-based", "base_url": "https://edge-eu.example.com"})); ok {
		t.Fatalf("a url-based connection taken for factory-based: %s", name)
	}
	out := factorytest.Run(t, buildSchema, &bob{}, factorytest.NewStore(t), v4(map[string]any{"mode": httpFactoryBased}))
	if res := out.Result; res.Status != protocol.BuildFailed || res.Error.Code != "factory_based_http" || out.Artifact != nil ||
		!strings.Contains(res.Error.Message, "connection edge-eu: a factory-based HTTP connection") {
		t.Fatalf("result %+v (error %+v)", res, res.Error)
	}
	if !logged(out.Log, "compile", "BOB decides no addresses") {
		t.Fatalf("the log:\n%s", logLines(out.Log))
	}
}

func TestBuildFailsWhenTold(t *testing.T) {
	b := &bob{}
	b.settings.Store(&settings{fail: true})
	out := factorytest.Run(t, buildSchema, b, factorytest.NewStore(t), noBadgeRequest(t))
	if res := out.Result; res.Status != protocol.BuildFailed || res.Error.Code != "knocked_out" || out.Artifact != nil {
		t.Fatalf("result %+v (error %+v)", res, res.Error)
	}
	if !logged(out.Log, "compile", "fail_builds is on") {
		t.Fatalf("the log:\n%s", logLines(out.Log))
	}
}
