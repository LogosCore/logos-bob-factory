package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"

	"github.com/logoscore/logos-golang-factory-core/pkg/factory"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

const maxMassDownloadListBytes = 2 << 20 // 2 MiB

var massDownloadExtensionPresets = map[string][]string{
	"documents": {
		".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx",
		".odt", ".ods", ".odp", ".rtf", ".txt", ".csv", ".tsv", ".md",
	},
	"credentials": {
		".kdbx", ".kdb", ".key", ".pem", ".pfx", ".p12", ".ppk",
		".rdp", ".ovpn", ".jks", ".keystore", ".env", ".netrc", ".pgpass",
	},
	"configs": {
		".conf", ".cfg", ".ini", ".yaml", ".yml", ".json", ".xml",
		".toml", ".properties", ".config", ".ps1", ".bat", ".cmd", ".sh",
	},
	"databases": {
		".sql", ".sqlite", ".sqlite3", ".db", ".mdb", ".accdb", ".bak", ".dump",
	},
	"archives": {
		".zip", ".7z", ".rar", ".tar", ".gz", ".tgz", ".bz2", ".xz",
	},
	"mail": {
		".pst", ".ost", ".eml", ".msg", ".mbox",
	},
	"source": {
		".go", ".py", ".js", ".ts", ".tsx", ".java", ".cs", ".cpp", ".c", ".h", ".rb", ".php", ".rs",
	},
}

func preprocessMassDownload(ctx context.Context, call factory.PreprocessCall) (factory.PreprocessResult, error) {
	mode, _ := protocol.ArgString(call.Args, "mode")
	if mode == "" {
		mode = "walk"
	}

	wireArgs := make(map[string]any)
	if maxRate, ok := protocol.ArgInt(call.Args, protocol.ParamMaxRate); ok && maxRate > 0 {
		wireArgs[protocol.ParamMaxRate] = maxRate
	}
	if cred, ok := protocol.ArgString(call.Args, protocol.ParamCredential); ok && cred != "" {
		wireArgs[protocol.ParamCredential] = cred
	}

	var progressPaths []string
	if pf, hasPF := call.File("progress_file"); hasPF {
		raw, err := call.ReadFile(ctx, pf)
		if err != nil {
			return factory.PreprocessResult{}, fmt.Errorf("read progress file: %w", err)
		}
		if len(raw) > maxMassDownloadListBytes {
			return factory.PreprocessResult{}, fmt.Errorf("progress file is %d bytes, max is %d", len(raw), maxMassDownloadListBytes)
		}
		if firstNonEmptyLine(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})) != "" {
			progressPaths, err = parseMassDownloadFileList(raw, pf.Name)
			if err != nil {
				return factory.PreprocessResult{}, fmt.Errorf("parse progress file: %w", err)
			}
		}
	}

	switch mode {
	case "walk":
		p, _ := protocol.ArgString(call.Args, "path")
		p = strings.TrimSpace(p)
		if p == "" {
			return factory.PreprocessResult{}, errors.New("root folder path is required in walk mode")
		}
		wireArgs["path"] = p
		presets, _ := protocol.ArgStrings(call.Args, "extension_presets")
		extraRaw, _ := protocol.ArgString(call.Args, "extensions")
		extraExts := strings.Split(extraRaw, ",")
		if merged := mergeMassDownloadExtensions(presets, extraExts); len(merged) > 0 {
			wireArgs["extensions"] = merged
		}
		if maxDays, ok := protocol.ArgInt(call.Args, "max_days"); ok && maxDays > 0 {
			wireArgs["max_days"] = maxDays
		}
		if maxSize, ok := protocol.ArgInt(call.Args, "max_size"); ok && maxSize > 0 {
			wireArgs["max_size"] = maxSize
		}
		if len(progressPaths) > 0 {
			wireArgs["skip_hashes"] = encodeProgressHashes(progressPaths)
		}
		return factory.PreprocessResult{Args: wireArgs}, nil

	case "list":
		file, hasFile := call.File("file_list")
		if !hasFile {
			return factory.PreprocessResult{}, errors.New("file list upload is required in list mode")
		}
		raw, err := call.ReadFile(ctx, file)
		if err != nil {
			return factory.PreprocessResult{}, fmt.Errorf("read file list: %w", err)
		}
		if len(raw) == 0 {
			return factory.PreprocessResult{}, errors.New("file list is empty")
		}
		if len(raw) > maxMassDownloadListBytes {
			return factory.PreprocessResult{}, fmt.Errorf("file list is %d bytes, max is %d", len(raw), maxMassDownloadListBytes)
		}
		paths, err := parseMassDownloadFileList(raw, file.Name)
		if err != nil {
			return factory.PreprocessResult{}, err
		}
		if len(progressPaths) > 0 {
			paths = subtractProgressPaths(paths, progressPaths)
			if len(paths) == 0 {
				return factory.PreprocessResult{}, errors.New("all paths in file list are already in progress file")
			}
		}
		wireArgs["paths"] = paths
		return factory.PreprocessResult{Args: wireArgs}, nil

	default:
		return factory.PreprocessResult{}, fmt.Errorf("unsupported mode %q", mode)
	}
}

// parseMassDownloadFileList extracts deduplicated file paths from a CSV/TSV
// exported by the file browser or a plain text file with one path per line.
func parseMassDownloadFileList(raw []byte, filename string) ([]string, error) {
	// Strip UTF-8 BOM if present.
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})

	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	firstLine := firstNonEmptyLine(raw)
	if firstLine == "" {
		return nil, errors.New("file list contains no file paths")
	}

	var (
		paths []string
		err   error
	)
	switch {
	case ext == ".tsv":
		paths, err = parseDelimitedFileList(raw, '\t')
	case ext == ".csv":
		paths, err = parseDelimitedFileList(raw, ',')
	case strings.ContainsRune(firstLine, '\t'):
		paths, err = parseDelimitedFileList(raw, '\t')
	case looksLikeCSVHeader(firstLine):
		paths, err = parseDelimitedFileList(raw, ',')
	default:
		paths = parsePlainTextFileList(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("parse file list: %w", err)
	}

	deduped := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		deduped = append(deduped, p)
	}
	if len(deduped) == 0 {
		return nil, errors.New("file list contains no file paths")
	}
	return deduped, nil
}

func firstNonEmptyLine(raw []byte) string {
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		s := strings.TrimSpace(strings.TrimRight(string(line), "\r"))
		if s != "" {
			return s
		}
	}
	return ""
}

func looksLikeCSVHeader(line string) bool {
	if !strings.ContainsRune(line, ',') {
		return false
	}
	r := csv.NewReader(strings.NewReader(line))
	r.LazyQuotes = true
	cols, err := r.Read()
	if err != nil || len(cols) < 2 {
		return false
	}
	for _, col := range cols {
		if strings.EqualFold(strings.TrimSpace(col), "path") {
			return true
		}
	}
	return false
}

func parseDelimitedFileList(raw []byte, comma rune) ([]string, error) {
	r := csv.NewReader(bytes.NewReader(raw))
	r.Comma = comma
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	pathCol := 0
	first := true
	var out []string
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(rec) == 0 {
			continue
		}
		if first {
			first = false
			if idx := findPathColumn(rec); idx >= 0 {
				pathCol = idx
				continue
			}
		}
		if pathCol >= len(rec) {
			continue
		}
		if p := strings.TrimSpace(rec[pathCol]); p != "" {
			out = append(out, p)
		}
	}
	return out, nil
}

func findPathColumn(header []string) int {
	for i, col := range header {
		if strings.EqualFold(strings.TrimSpace(col), "path") {
			return i
		}
	}
	return -1
}

func parsePlainTextFileList(raw []byte) []string {
	lines := strings.Split(string(raw), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		p := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func mergeMassDownloadExtensions(presets, extra []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(raw string) {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			return
		}
		if !strings.HasPrefix(s, ".") {
			s = "." + s
		}
		if seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, preset := range presets {
		for _, ext := range massDownloadExtensionPresets[strings.ToLower(strings.TrimSpace(preset))] {
			add(ext)
		}
	}
	for _, ext := range extra {
		add(ext)
	}
	return out
}

// normalizeProgressPath canonicalizes a remote file path for resume matching:
// Windows drive paths (C:\...) and SMB UNC paths (\\host\share\...) use '\'
// separators and lowercase comparison; POSIX paths keep exact case.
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
			parts := splitNonEmpty(rest, '\\')
			return strings.ToLower(`\\` + strings.Join(parts, `\`))
		}
		drive := strings.ToLower(s[:2])
		rest := s[2:]
		if rest == "" {
			return drive
		}
		parts := splitNonEmpty(rest, '\\')
		if len(parts) == 0 {
			return drive + `\`
		}
		return drive + `\` + strings.ToLower(strings.Join(parts, `\`))
	}
	return path.Clean(s)
}

func splitNonEmpty(s string, sep byte) []string {
	var out []string
	for _, seg := range strings.Split(s, string(sep)) {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func hashProgressPath(raw string) [8]byte {
	sum := sha256.Sum256([]byte(normalizeProgressPath(raw)))
	var h [8]byte
	copy(h[:], sum[:8])
	return h
}

func encodeProgressHashes(paths []string) string {
	seen := make(map[[8]byte]struct{}, len(paths))
	buf := make([]byte, 0, len(paths)*8)
	for _, p := range paths {
		if normalizeProgressPath(p) == "" {
			continue
		}
		h := hashProgressPath(p)
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		buf = append(buf, h[:]...)
	}
	return base64.RawStdEncoding.EncodeToString(buf)
}

func subtractProgressPaths(paths, progress []string) []string {
	done := make(map[string]struct{}, len(progress))
	for _, p := range progress {
		if norm := normalizeProgressPath(p); norm != "" {
			done[norm] = struct{}{}
		}
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, ok := done[normalizeProgressPath(p)]; ok {
			continue
		}
		out = append(out, p)
	}
	return out
}
