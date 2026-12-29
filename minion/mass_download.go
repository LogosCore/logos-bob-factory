package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// massDownload walks a directory breadth first and downloads every regular
// file matching the requested extensions, max age (days), and max size.
// Symlinks are not followed. Each matched file travels in its own transfer
// (shared max_rate bucket when set); per-file read or transfer errors are
// counted under Failed without aborting the rest of the walk.
func (r *runner) massDownload(ctx context.Context, t *task, args protocol.Args) {
	maxRate, _ := protocol.ArgInt(args, massDownloadMaxRate)
	cred, err := protocol.ArgCredential(args, massDownloadCredential)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	bucket := newRateBucket(maxRate, time.Now())

	if paths, _ := protocol.ArgStrings(args, massDownloadPaths); len(paths) > 0 {
		r.massDownloadList(ctx, t, paths, bucket, cred)
		return
	}

	path, _ := protocol.ArgString(args, massDownloadPath)
	if path == "" {
		r.end(t, false, nil, "no path")
		return
	}
	rawExts, _ := protocol.ArgStrings(args, massDownloadExtensions)
	exts := normalizeExtensions(rawExts)
	maxDays, _ := protocol.ArgInt(args, massDownloadMaxDays)
	maxSize, _ := protocol.ArgInt(args, massDownloadMaxSize)

	var cutoff time.Time
	if maxDays > 0 {
		cutoff = time.Now().Add(-time.Duration(maxDays) * 24 * time.Hour)
	}

	skipRaw, _ := protocol.ArgString(args, massDownloadSkipHashes)
	skip, err := decodeProgressHashes(skipRaw)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}

	if u, ok := parseUNCPath(path); ok && !useAmbientWindowsShareFS(u, cred) {
		r.smbMassDownload(ctx, t, u, exts, cutoff, maxDays > 0, maxSize, bucket, cred, skip)
		return
	}

	root, err := hostPath(path)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	info, err := os.Stat(root)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	if !info.IsDir() {
		r.end(t, false, nil, root+" is not a directory")
		return
	}

	r.massDownloadLocalQueue(ctx, t, root, []string{root}, exts, cutoff, maxDays > 0, maxSize, bucket, 0, 0, skip)
}

// massDownloadList downloads an explicit list of local and/or SMB file paths,
// reusing one SMB2 session per host and sharing the task's rate bucket.
func (r *runner) massDownloadList(ctx context.Context, t *task, paths []string, bucket *rateBucket, cred *protocol.Credential) {
	smbClients := make(map[string]*smbClient)
	smbFailedHost := make(map[string]bool)
	defer func() {
		for _, cli := range smbClients {
			cli.close()
		}
	}()

	m := protocol.MassFileDownload{
		Root:    fmt.Sprintf("file list (%d paths)", len(paths)),
		Entries: uint64(len(paths)),
	}
	reported := time.Now()
	report := func(force bool) {
		if force || time.Since(reported) >= walkReport {
			r.write(t, nil, m)
			reported = time.Now()
		}
	}

	for _, raw := range paths {
		if ctx.Err() != nil {
			m.Current = ""
			r.write(t, nil, m)
			r.end(t, false, nil, "cancelled")
			return
		}
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		m.Matched++
		m.Current = p
		report(false)

		var (
			size   uint64
			failed string
		)
		if u, ok := parseUNCPath(p); ok && !useAmbientWindowsShareFS(u, cred) {
			if u.Share == "" || u.Rel == "" {
				failed = u.Full + " is not a file"
			} else {
				hostKey := strings.ToLower(u.Host)
				if smbFailedHost[hostKey] {
					failed = "smb host unavailable"
				} else {
					cli, ok := smbClients[hostKey]
					if !ok {
						var err error
						cli, err = openSMB(ctx, r, t, u.Host, cred)
						if err != nil {
							smbFailedHost[hostKey] = true
							failed = err.Error()
						} else {
							smbClients[hostKey] = cli
						}
					}
					if failed == "" {
						sh, err := cli.mount(u.Share)
						if err != nil {
							failed = err.Error()
						} else {
							size, failed = r.sendSMBMatchedFile(ctx, t, sh, u.Rel, u.Full, bucket)
						}
					}
				}
			}
		} else {
			abs, err := hostPath(p)
			if err != nil {
				failed = err.Error()
			} else {
				size, failed = r.sendMassFile(ctx, t, abs, bucket)
			}
		}

		if ctx.Err() != nil {
			m.Current = ""
			r.write(t, nil, m)
			r.end(t, false, nil, "cancelled")
			return
		}
		if failed != "" {
			m.Failed++
		} else {
			m.Downloaded++
			m.Bytes += size
		}
		report(false)
	}

	m.Current = ""
	r.write(t, nil, m)
	r.end(t, true, nil, "")
}

func (r *runner) massDownloadLocalQueue(ctx context.Context, t *task, root string, initial []string, exts map[string]bool, cutoff time.Time, checkAge bool, maxSize int64, bucket *rateBucket, initFolders, initEntries uint64, skip map[[8]byte]struct{}) {
	queue := append([]string(nil), initial...)
	m := protocol.MassFileDownload{Root: root, Folders: initFolders, Entries: initEntries}
	reported := time.Now()
	report := func(force bool) {
		if force || time.Since(reported) >= walkReport {
			r.write(t, nil, m)
			reported = time.Now()
		}
	}

	for len(queue) > 0 {
		if ctx.Err() != nil {
			m.Current = ""
			r.write(t, nil, m)
			r.end(t, false, nil, "cancelled")
			return
		}
		dirPath := queue[0]
		queue = queue[1:]
		m.Current = dirPath

		dir, err := os.ReadDir(dirPath)
		if err != nil && len(dir) == 0 {
			m.Unread++
			report(false)
			continue
		}
		m.Folders++
		m.Entries += uint64(len(dir))

		for _, e := range dir {
			if ctx.Err() != nil {
				m.Current = ""
				r.write(t, nil, m)
				r.end(t, false, nil, "cancelled")
				return
			}
			full := filepath.Join(dirPath, e.Name())
			// Symlinks are neither entered nor followed: e.IsDir() and
			// e.Type().IsRegular() are both false for symlinks.
			if e.IsDir() {
				queue = append(queue, full)
				continue
			}
			if !e.Type().IsRegular() {
				m.Skipped++
				continue
			}
			if len(skip) > 0 && hasProgressHash(skip, full) {
				m.Skipped++
				continue
			}
			if len(exts) > 0 && !exts[strings.ToLower(filepath.Ext(e.Name()))] {
				m.Skipped++
				continue
			}
			fi, err := e.Info()
			if err != nil {
				m.Failed++
				continue
			}
			if checkAge && fi.ModTime().Before(cutoff) {
				m.Skipped++
				continue
			}
			if maxSize > 0 && fi.Size() > maxSize {
				m.Skipped++
				continue
			}

			m.Matched++
			m.Current = full
			report(false)

			size, failed := r.sendMassFile(ctx, t, full, bucket)
			if ctx.Err() != nil {
				m.Current = ""
				r.write(t, nil, m)
				r.end(t, false, nil, "cancelled")
				return
			}
			if failed != "" {
				m.Failed++
			} else {
				m.Downloaded++
				m.Bytes += size
			}
			report(false)
		}
		report(false)
	}

	m.Current = ""
	r.write(t, nil, m)
	r.end(t, true, nil, "")
}

// sendMassFile opens one matched file and transfers it to core using the
// task's shared rate bucket.
func (r *runner) sendMassFile(ctx context.Context, t *task, abs string, bucket *rateBucket) (uint64, string) {
	f, err := os.Open(abs)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, err.Error()
	}
	if !info.Mode().IsRegular() {
		return 0, abs + " is not a file"
	}
	x := newTransfer(abs, f, uint64(info.Size()), false)
	x.bucket = bucket
	if failed := r.sendTransfer(ctx, t, x); failed != "" {
		return 0, failed
	}
	return x.total, ""
}

// normalizeExtensions lowercases extensions and ensures a leading dot
// (e.g. "pdf", ".PDF" -> ".pdf"). Empty entries are ignored.
func normalizeExtensions(raw []string) map[string]bool {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]bool, len(raw))
	for _, s := range raw {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if !strings.HasPrefix(s, ".") {
			s = "." + s
		}
		out[s] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeProgressPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	isWinDrive := len(s) >= 2 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) && s[1] == ':'
	isUNC := strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, "//")
	if isWinDrive || isUNC {
		s = strings.ReplaceAll(s, "/", `\`)
		if isUNC {
			rest := strings.TrimLeft(s, `\`)
			var parts []string
			for _, seg := range strings.Split(rest, `\`) {
				if seg != "" {
					parts = append(parts, seg)
				}
			}
			return strings.ToLower(`\\` + strings.Join(parts, `\`))
		}
		drive := strings.ToLower(s[:2])
		rest := s[2:]
		if rest == "" {
			return drive
		}
		var parts []string
		for _, seg := range strings.Split(rest, `\`) {
			if seg != "" {
				parts = append(parts, seg)
			}
		}
		if len(parts) == 0 {
			return drive + `\`
		}
		return drive + `\` + strings.ToLower(strings.Join(parts, `\`))
	}
	return path.Clean(s)
}

func decodeProgressHashes(raw string) (map[[8]byte]struct{}, error) {
	if raw == "" {
		return nil, nil
	}
	b, err := base64.RawStdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid skip_hashes: %w", err)
	}
	if len(b)%8 != 0 {
		return nil, errors.New("invalid skip_hashes length")
	}
	out := make(map[[8]byte]struct{}, len(b)/8)
	for i := 0; i < len(b); i += 8 {
		var h [8]byte
		copy(h[:], b[i:i+8])
		out[h] = struct{}{}
	}
	return out, nil
}

func hasProgressHash(skip map[[8]byte]struct{}, rawPath string) bool {
	sum := sha256.Sum256([]byte(normalizeProgressPath(rawPath)))
	var h [8]byte
	copy(h[:], sum[:8])
	_, ok := skip[h]
	return ok
}
