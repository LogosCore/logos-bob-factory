package main

import (
	"slices"
	"testing"

	"github.com/logoscore/logos-golang-factory-core/pkg/factorytest"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

func TestParseMassDownloadFileList(t *testing.T) {
	cases := []struct {
		name     string
		filename string
		body     string
		want     []string
		wantErr  bool
	}{
		{
			name:     "csv from file browser with BOM and quoted commas",
			filename: "machine-files.csv",
			body: "\xef\xbb\xbfpath,size,last_modified\r\n" +
				"\"C:\\Users\\Alice\\report, final.pdf\",1.5 MB,2026-04-10T12:00:00Z\r\n" +
				"C:\\Users\\Alice\\notes.txt,512 B,2026-04-11T08:00:00Z\r\n" +
				"C:\\Users\\Alice\\notes.txt,512 B,2026-04-11T08:00:00Z\r\n",
			want: []string{`C:\Users\Alice\report, final.pdf`, `C:\Users\Alice\notes.txt`},
		},
		{
			name:     "tsv from file browser with SMB paths",
			filename: "share-files.tsv",
			body: "path\tsize\tlast_modified\n" +
				"\\\\10.10.10.2\\Finance\\q1.xlsx\t2.0 MB\t2026-04-10T12:00:00Z\n" +
				"\\\\10.10.10.2\\Finance\\q2.xlsx\t1.0 MB\t\n",
			want: []string{`\\10.10.10.2\Finance\q1.xlsx`, `\\10.10.10.2\Finance\q2.xlsx`},
		},
		{
			name:     "plain txt preserves commas in filenames",
			filename: "targets.txt",
			body:     "\n/etc/passwd\r\n/home/alice/budget, 2026.xlsx\n/etc/passwd\n",
			want:     []string{"/etc/passwd", "/home/alice/budget, 2026.xlsx"},
		},
		{
			name:     "unknown extension auto-detects CSV header",
			filename: "export.dat",
			body:     "size,path,last_modified\n1 KB,/var/log/auth.log,2026-04-10T00:00:00Z\n",
			want:     []string{"/var/log/auth.log"},
		},
		{
			name:     "unknown extension auto-detects TSV",
			filename: "export",
			body:     "path\tsize\n/etc/hosts\t128 B\n",
			want:     []string{"/etc/hosts"},
		},
		{
			name:     "header only returns error",
			filename: "empty.csv",
			body:     "path,size,last_modified\n",
			wantErr:  true,
		},
		{
			name:     "blank file returns error",
			filename: "blank.txt",
			body:     "   \n\r\n",
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseMassDownloadFileList([]byte(tc.body), tc.filename)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPreprocessMassDownload(t *testing.T) {
	pre := preprocessors["mass_download"]

	// 1. Walk mode expands extension_presets + merges extra extensions, forwards max_rate and credential.
	rep, err := factorytest.Preprocess(t, buildSchema, pre, nil, protocol.PreprocessRequest{
		Command: "mass_download",
		OS:      "windows",
		Args: map[string]any{
			"mode":                   "walk",
			"path":                   `\\10.10.10.2\Finance`,
			"extension_presets":      []any{"mail"},
			"extensions":             "pdf, .PST, , custom",
			"max_days":               float64(7),
			"max_size":               float64(1048576),
			protocol.ParamMaxRate:    float64(512000),
			protocol.ParamCredential: "cred-123",
		},
		Credentials: map[string]protocol.Credential{
			"cred-123": {ID: "cred-123", Type: protocol.CredentialTypePlaintext, Username: "smbuser", Password: "smbpass123"},
		},
	})
	if err != nil {
		t.Fatalf("walk mode error: %v", err)
	}
	if rep.Args["path"] != `\\10.10.10.2\Finance` || rep.Args[protocol.ParamCredential] != "cred-123" {
		t.Fatalf("unexpected walk wire args: %+v", rep.Args)
	}
	exts, ok := rep.Args["extensions"].([]string)
	if !ok || !slices.Contains(exts, ".pst") || !slices.Contains(exts, ".pdf") || !slices.Contains(exts, ".custom") {
		t.Fatalf("unexpected merged extensions: %#v", rep.Args["extensions"])
	}
	if len(exts) != len(massDownloadExtensionPresets["mail"])+2 {
		t.Fatalf("expected deduplicated mail preset + 2 extra extensions, got %v", exts)
	}
	if _, hasPaths := rep.Args["paths"]; hasPaths {
		t.Fatalf("walk mode should not set paths: %+v", rep.Args)
	}

	// 2. List mode downloads uploaded CSV and emits wire paths.
	store := factorytest.NewStore(t)
	file := store.File(protocol.NewID(), "filtered.csv", "text/csv",
		[]byte("path,size,last_modified\n/etc/hosts,100 B,2026-04-10T00:00:00Z\n/etc/passwd,2 KB,2026-04-10T00:00:00Z\n"))

	rep, err = factorytest.Preprocess(t, buildSchema, pre, store, protocol.PreprocessRequest{
		Command: "mass_download",
		OS:      "linux",
		Args: map[string]any{
			"mode":                "list",
			"file_list":           file.ID,
			protocol.ParamMaxRate: float64(65536),
		},
		Files: map[string]protocol.BuildFile{
			file.ID: file,
		},
	})
	if err != nil {
		t.Fatalf("list mode error: %v", err)
	}
	paths, ok := rep.Args["paths"].([]string)
	if !ok || !slices.Equal(paths, []string{"/etc/hosts", "/etc/passwd"}) {
		t.Fatalf("unexpected list wire paths: %#v", rep.Args["paths"])
	}
	if rep.Args[protocol.ParamMaxRate] != int64(65536) {
		t.Fatalf("unexpected max_rate: %#v", rep.Args[protocol.ParamMaxRate])
	}

	// 3. List mode with progress_file subtracts already-downloaded paths (case-insensitive for Windows/UNC, exact for POSIX).
	prog := store.File(protocol.NewID(), "progress.txt", "text/plain",
		[]byte("/etc/hosts\n\\\\10.10.10.2\\finance\\q1.xlsx\n"))
	list2 := store.File(protocol.NewID(), "list2.txt", "text/plain",
		[]byte("/etc/hosts\n/etc/HOSTS\n\\\\10.10.10.2\\Finance\\Q1.xlsx\n/etc/passwd\n"))
	rep, err = factorytest.Preprocess(t, buildSchema, pre, store, protocol.PreprocessRequest{
		Command: "mass_download",
		OS:      "linux",
		Args: map[string]any{
			"mode":          "list",
			"file_list":     list2.ID,
			"progress_file": prog.ID,
		},
		Files: map[string]protocol.BuildFile{
			list2.ID: list2,
			prog.ID:  prog,
		},
	})
	if err != nil {
		t.Fatalf("list resume error: %v", err)
	}
	paths, ok = rep.Args["paths"].([]string)
	if !ok || !slices.Equal(paths, []string{"/etc/HOSTS", "/etc/passwd"}) {
		t.Fatalf("unexpected resumed list paths: %#v", rep.Args["paths"])
	}

	// 4. Walk mode with progress_file emits compact skip_hashes.
	rep, err = factorytest.Preprocess(t, buildSchema, pre, store, protocol.PreprocessRequest{
		Command: "mass_download",
		OS:      "windows",
		Args: map[string]any{
			"mode":          "walk",
			"path":          `\\10.10.10.2\Finance`,
			"progress_file": prog.ID,
		},
		Files: map[string]protocol.BuildFile{
			prog.ID: prog,
		},
	})
	if err != nil {
		t.Fatalf("walk resume error: %v", err)
	}
	skipHashes, _ := rep.Args["skip_hashes"].(string)
	if skipHashes == "" {
		t.Fatalf("expected non-empty skip_hashes, got %+v", rep.Args)
	}
}
