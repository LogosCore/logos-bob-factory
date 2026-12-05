package main

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// software lists what is installed on the host: each package's or
// program's name, version, publisher, architecture, the day it was
// installed, its size and where it is listed. On Linux from the package
// databases it finds: dpkg's, apk's, pacman's, and rpm's through the rpm
// command; on Windows from the registry's uninstall keys (the machine's,
// both views, and the minion's user's), as Apps & features lists them:
// not system components or updates.
func (r *runner) software(ctx context.Context, t *task) {
	ps, err := hostSoftware(ctx)
	if err != nil {
		r.end(t, false, nil, "software: "+err.Error())
		return
	}
	r.sendTable(t, "Software", softwareColumns, softwareRows(ps))
}

// pkg is one installed package or program: installed "" and size -1 where
// not known.
type pkg struct {
	name, version, publisher, arch, installed, source string
	size                                              int64
}

var softwareColumns = []protocol.TableColumn{
	textCol("name", "Name"), textCol("version", "Version"), textCol("publisher", "Publisher"), textCol("arch", "Arch"),
	textCol("installed", "Installed"), {Key: "size", Label: "Size", Type: protocol.FieldBytes}, textCol("source", "Source"),
}

// softwareRows are the packages as rows, by name, case aside.
func softwareRows(ps []pkg) [][]any {
	slices.SortStableFunc(ps, func(a, b pkg) int { return strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name)) })
	rows := make([][]any, 0, len(ps))
	for _, p := range ps {
		var size any
		if p.size >= 0 {
			size = p.size
		}
		rows = append(rows, []any{p.name, orNil(p.version), orNil(p.publisher), orNil(p.arch), orNil(p.installed), size, p.source})
	}
	return rows
}

// day is a unix time as the installed column says it: the host's day,
// yyyy.mm.dd; "" for none.
func day(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return time.Unix(unix, 0).Format("2006.01.02")
}

// windowsDay is a registry InstallDate (yyyymmdd) as the installed column
// says it; "" for one that is no date.
func windowsDay(s string) string {
	if _, err := time.Parse("20060102", strings.TrimSpace(s)); err != nil {
		return ""
	}
	s = strings.TrimSpace(s)
	return s[:4] + "." + s[4:6] + "." + s[6:]
}

// stanzas are a Debian control file's (dpkg's status, apk's installed)
// paragraphs, each its fields by name; a line that starts with a space
// goes on the field before it. sep is what parts a name from its value:
// ": " (dpkg), ":" (apk).
func stanzas(text, sep string) []map[string]string {
	var out []map[string]string
	cur, last := map[string]string{}, ""
	flush := func() {
		if len(cur) > 0 {
			out = append(out, cur)
		}
		cur, last = map[string]string{}, ""
	}
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.TrimSpace(line) == "":
			flush()
		case line[0] == ' ' || line[0] == '\t':
			if last != "" {
				cur[last] += "\n" + strings.TrimSpace(line)
			}
		default:
			if k, v, ok := strings.Cut(line, sep); ok {
				last = strings.TrimSpace(k)
				cur[last] = strings.TrimSpace(v)
			}
		}
	}
	flush()
	return out
}

// parseDpkgStatus reads dpkg's status file: its installed packages, each
// Installed-Size in KiB.
func parseDpkgStatus(text string) []pkg {
	var out []pkg
	for _, s := range stanzas(text, ":") {
		if st := strings.Fields(s["Status"]); len(st) < 3 || st[2] != "installed" || s["Package"] == "" {
			continue
		}
		p := pkg{name: s["Package"], version: s["Version"], publisher: s["Maintainer"], arch: s["Architecture"], source: "dpkg", size: -1}
		if kb, err := strconv.ParseInt(s["Installed-Size"], 10, 64); err == nil {
			p.size = kb << 10
		}
		out = append(out, p)
	}
	return out
}

// parseApkInstalled reads apk's installed database: P name, V version, A
// arch, I installed size in bytes, m maintainer.
func parseApkInstalled(text string) []pkg {
	var out []pkg
	for _, s := range stanzas(text, ":") {
		if s["P"] == "" {
			continue
		}
		p := pkg{name: s["P"], version: s["V"], publisher: s["m"], arch: s["A"], source: "apk", size: -1}
		if n, err := strconv.ParseInt(s["I"], 10, 64); err == nil {
			p.size = n
		}
		out = append(out, p)
	}
	return out
}

// parsePacmanDesc reads a pacman local package's desc: %FIELD% lines, each
// followed by its value's lines.
func parsePacmanDesc(text string) (pkg, bool) {
	v := map[string]string{}
	field := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "%") && strings.HasSuffix(line, "%") && len(line) > 2:
			field = line
		case line == "":
			field = ""
		case field != "" && v[field] == "":
			v[field] = line
		}
	}
	if v["%NAME%"] == "" {
		return pkg{}, false
	}
	p := pkg{name: v["%NAME%"], version: v["%VERSION%"], publisher: v["%PACKAGER%"], arch: v["%ARCH%"], source: "pacman", size: -1}
	if n, err := strconv.ParseInt(v["%INSTALLDATE%"], 10, 64); err == nil {
		p.installed = day(n)
	}
	if n, err := strconv.ParseInt(v["%SIZE%"], 10, 64); err == nil {
		p.size = n
	}
	return p, true
}

// parseRpmQuery reads rpm -qa's lines in rpmQueryFormat (hosttables_linux.go); rpm says "(none)"
// for a field a package has not.
func parseRpmQuery(text string) []pkg {
	var out []pkg
	for _, line := range strings.Split(text, "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 6 || f[0] == "" {
			continue
		}
		for i := range f {
			if f[i] == "(none)" {
				f[i] = ""
			}
		}
		p := pkg{name: f[0], version: f[1], arch: f[2], publisher: f[3], source: "rpm", size: -1}
		if n, err := strconv.ParseInt(f[4], 10, 64); err == nil {
			p.installed = day(n)
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(f[5]), 10, 64); err == nil {
			p.size = n
		}
		out = append(out, p)
	}
	return out
}
