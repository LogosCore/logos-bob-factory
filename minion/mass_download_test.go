package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// runMassDownload runs opMassDownload, accepting every chunk (or refusing
// transfers whose path matches refusePath), and returns the downloaded file
// bodies keyed by path, the last MassFileDownload progress, and whether the
// task ended ok.
func runMassDownload(t *testing.T, args protocol.Args, refusePath string) (map[string][]byte, protocol.MassFileDownload, bool) {
	t.Helper()
	r := newRunner(description{Ops: []uint64{opMassDownload}}, &schedule{interval: time.Second})
	r.start(protocol.TaskItem{T: protocol.ItemTask, Task: bytes.Repeat([]byte{9}, 16), Cmd: opMassDownload, Args: args})

	type active struct {
		path  string
		total uint64
		buf   []byte
	}
	xfers := map[string]*active{}
	files := map[string][]byte{}
	var last protocol.MassFileDownload
	var done bool
	var ok bool

	deadline := time.Now().Add(10 * time.Second)
	for !done && time.Now().Before(deadline) {
		if !r.pending() {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		items := r.outgoing()
		if len(items) == 0 {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		r.delivered(items)
		for i, item := range items {
			switch v := item.(type) {
			case protocol.ChunkItem:
				if err := v.Validate(); err != nil {
					t.Fatalf("chunk: %v", err)
				}
				key := hex.EncodeToString(v.Xfer)
				a := xfers[key]
				if a == nil {
					if v.Off != 0 || v.Total == nil {
						t.Fatalf("first chunk without off=0/total: %+v", v)
					}
					if refusePath != "" && v.Name == refusePath {
						idx := i
						r.take(coreSays(t, protocol.ErrItem{T: protocol.ItemErr, Code: protocol.ErrItemTooLarge, Msg: "too large", Item: &idx}), items)
						continue
					}
					a = &active{path: v.Name, total: *v.Total}
					xfers[key] = a
				}
				if v.Off != uint64(len(a.buf)) {
					t.Fatalf("chunk for %s at %d, have %d", a.path, v.Off, len(a.buf))
				}
				a.buf = append(a.buf, v.Data...)
				next := uint64(len(a.buf))
				if next == a.total {
					sum := sha256.Sum256(a.buf)
					if !bytes.Equal(v.SHA256, sum[:]) {
						t.Fatalf("sha256 mismatch for %s", a.path)
					}
					files[a.path] = a.buf
				}
				r.take(coreSays(t, protocol.AckItem{T: protocol.ItemAck, Xfer: v.Xfer, Next: &next}), items)
			case protocol.ResultItem:
				if err := v.Validate(); err != nil {
					t.Fatalf("result part %d: %v", v.Seq, err)
				}
				if len(v.Data) > 0 {
					m, err := protocol.ReadMassFileDownload(v.Seq, asCore(t, protocol.ResultMassFileDownload, v.Data))
					if err != nil {
						t.Fatal(err)
					}
					last = *m
				}
				if v.Done {
					done = true
					ok = v.OK != nil && *v.OK
				}
			}
		}
	}
	if !done {
		t.Fatal("mass_download did not finish before deadline")
	}
	return files, last, ok
}

func TestMassDownloadFiltersAndErrors(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}

	// Matches: .pdf (case-insensitive) and .txt, recent, small.
	goodPDF := filepath.Join(root, "report.PDF")
	goodTXT := filepath.Join(sub, "notes.txt")
	// Skipped: wrong extension.
	wrongExt := filepath.Join(root, "image.png")
	// Skipped: too large (> 100 bytes).
	tooBig := filepath.Join(sub, "big.txt")
	// Skipped: too old (> 7 days).
	tooOld := filepath.Join(sub, "old.pdf")
	// Matched, then refused by core (counted as Failed, does not stop the rest).
	refused := filepath.Join(root, "refused.txt")

	for p, body := range map[string][]byte{
		goodPDF:  []byte("pdf-bytes"),
		goodTXT:  []byte("hello notes"),
		wrongExt: []byte("png-bytes"),
		tooBig:   bytes.Repeat([]byte("x"), 200),
		tooOld:   []byte("old-pdf"),
		refused:  []byte("refused-body"),
	} {
		if err := os.WriteFile(p, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(tooOld, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	// Symlink to a matching file: should be skipped (not followed).
	_ = os.Symlink(goodPDF, filepath.Join(root, "link.pdf"))

	files, last, ok := runMassDownload(t, protocol.Args{
		massDownloadPath:       root,
		massDownloadExtensions: []any{"pdf", ".TXT"},
		massDownloadMaxDays:    int64(7),
		massDownloadMaxSize:    int64(100),
	}, refused)

	if !ok {
		t.Fatalf("expected task ok, got failed; last=%+v", last)
	}
	if len(files) != 2 || string(files[goodPDF]) != "pdf-bytes" || string(files[goodTXT]) != "hello notes" {
		t.Fatalf("unexpected downloaded files: %v", files)
	}
	if last.Root != root || last.Matched != 3 || last.Downloaded != 2 || last.Failed != 1 ||
		last.Bytes != uint64(len("pdf-bytes")+len("hello notes")) || last.Current != "" {
		t.Fatalf("unexpected progress: %+v", last)
	}
	if last.Folders != 2 || last.Skipped < 3 {
		t.Fatalf("unexpected walk counters: %+v", last)
	}
}

func TestMassDownloadListMode(t *testing.T) {
	root := t.TempDir()
	f1 := filepath.Join(root, "a.txt")
	f2 := filepath.Join(root, "b.bin")
	missing := filepath.Join(root, "does-not-exist.txt")
	if err := os.WriteFile(f1, []byte("alpha"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("beta-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	files, last, ok := runMassDownload(t, protocol.Args{
		massDownloadPaths: []any{f1, missing, root, f2},
	}, "")

	if !ok {
		t.Fatalf("expected task ok, got failed; last=%+v", last)
	}
	if len(files) != 2 || string(files[f1]) != "alpha" || string(files[f2]) != "beta-bytes" {
		t.Fatalf("unexpected downloaded files: %v", files)
	}
	if last.Entries != 4 || last.Matched != 4 || last.Downloaded != 2 || last.Failed != 2 ||
		last.Bytes != uint64(len("alpha")+len("beta-bytes")) || last.Current != "" {
		t.Fatalf("unexpected list progress: %+v", last)
	}
}
