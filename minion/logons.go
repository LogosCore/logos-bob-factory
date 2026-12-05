package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// logons lists who is logged on to the host: each session's user, its
// name (a terminal or a seat; Windows' id and station), kind, state, where
// it comes from, when it started and its leading process. On Linux from
// logind's sessions (/run/systemd/sessions, its users' sessions alone), or
// utmp where logind keeps none (its USER_PROCESS entries, as who reads
// them); on Windows from the Terminal Services API (WTSEnumerateSessions),
// the sessions a user holds.
func (r *runner) logons(t *task) {
	ls, err := hostLogons()
	if err != nil {
		r.end(t, false, nil, "logons: "+err.Error())
		return
	}
	r.sendTable(t, "Logons", logonColumns, logonRows(ls))
}

// logon is a session on the host: started 0 and pid 0 where not known.
type logon struct {
	user, session, kind, state, from string
	started                          int64
	pid                              int
}

var logonColumns = []protocol.TableColumn{
	textCol("user", "User"), textCol("session", "Session"), textCol("type", "Type"), textCol("state", "State"),
	textCol("from", "From"), {Key: "started", Label: "Started", Type: protocol.FieldDatetime}, intCol("pid", "PID"),
}

// logonRows are the sessions as rows, as they started.
func logonRows(ls []logon) [][]any {
	slices.SortStableFunc(ls, func(a, b logon) int { return int(min(max(a.started-b.started, -1), 1)) })
	rows := make([][]any, 0, len(ls))
	for _, l := range ls {
		rows = append(rows, []any{orNil(l.user), orNil(l.session), orNil(l.kind), orNil(l.state), orNil(l.from), orNil(l.started),
			orNil(int64(l.pid))})
	}
	return rows
}

// parseLogindSession reads one of logind's session files (KEY=value lines):
// false for a session not a user's (a greeter's, a user manager's).
func parseLogindSession(id, text string) (logon, bool) {
	v := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		if k, val, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(k, "#") {
			v[k] = val
		}
	}
	if !strings.HasPrefix(v["CLASS"], "user") {
		return logon{}, false
	}
	l := logon{user: v["USER"], session: id, kind: v["TYPE"], state: v["STATE"], from: v["REMOTE_HOST"]}
	if where := cmpOr(v["TTY"], v["SEAT"]); where != "" {
		l.session += " (" + where + ")"
	}
	if v["SERVICE"] != "" {
		l.kind = strings.TrimSpace(l.kind + " via " + v["SERVICE"])
	}
	if v["REMOTE_USER"] != "" && l.from != "" {
		l.from = v["REMOTE_USER"] + "@" + l.from
	}
	if us, err := strconv.ParseInt(v["REALTIME"], 10, 64); err == nil {
		l.started = us / 1e6
	}
	l.pid, _ = strconv.Atoi(v["LEADER"])
	return l, true
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// utmpLayout is where a struct utmp keeps the fields a list reads: glibc's
// is 384 bytes where its time is 32-bit words (x86, 32-bit ARM), 400 where
// it is a struct timeval (64-bit ARM and others).
type utmpLayout struct {
	size, tv int
	tv64     bool
}

var (
	utmp384 = utmpLayout{size: 384, tv: 340}
	utmp400 = utmpLayout{size: 400, tv: 344, tv64: true}
)

const utmpUserProcess = 7

// parseUtmp reads utmp's records: its USER_PROCESS ones, each a user's
// terminal.
func parseUtmp(b []byte, l utmpLayout) []logon {
	le := binary.LittleEndian
	var out []logon
	for ; len(b) >= l.size; b = b[l.size:] {
		if int16(le.Uint16(b)) != utmpUserProcess {
			continue
		}
		started := int64(int32(le.Uint32(b[l.tv:])))
		if l.tv64 {
			started = int64(le.Uint64(b[l.tv:]))
		}
		out = append(out, logon{user: cString(b[44:76]), session: cString(b[8:40]), kind: "tty", from: cString(b[76:332]),
			started: started, pid: int(int32(le.Uint32(b[4:])))})
	}
	return out
}

// cString is a C string in b: to its first NUL.
func cString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return strings.ToValidUTF8(string(b), "?")
}

// WTSINFOW (WTSQuerySessionInformation's WTSSessionInfo): its fields'
// offsets. Its LARGE_INTEGERs make it 8-aligned on 32 and 64 bits alike.
const (
	wtsInfoSize    = 216
	wtsInfoState   = 0
	wtsInfoID      = 4
	wtsInfoStation = 32  // WCHAR[32]
	wtsInfoDomain  = 96  // WCHAR[17]
	wtsInfoUser    = 130 // WCHAR[21]
	wtsInfoLogon   = 200 // LARGE_INTEGER, FILETIME's 100 ns since 1601
)

// wtsStates name WTS_CONNECTSTATE_CLASS's values.
var wtsStates = []string{"active", "connected", "connecting", "shadowing", "disconnected", "idle", "listening", "reset", "down",
	"initializing"}

// wtsInfo is what a WTSINFOW says of a session.
type wtsInfo struct {
	id                    uint32
	state                 string
	station, domain, user string
	logon                 int64
}

// parseWTSInfo reads a WTSINFOW.
func parseWTSInfo(b []byte) (wtsInfo, error) {
	le := binary.LittleEndian
	if len(b) < wtsInfoSize {
		return wtsInfo{}, fmt.Errorf("WTSINFO: %d bytes of %d", len(b), wtsInfoSize)
	}
	w := wtsInfo{id: le.Uint32(b[wtsInfoID:]), state: wtsStateName(le.Uint32(b[wtsInfoState:])),
		station: wString(b[wtsInfoStation:wtsInfoDomain]), domain: wString(b[wtsInfoDomain:wtsInfoUser]),
		user: wString(b[wtsInfoUser : wtsInfoUser+42])}
	if ft := int64(le.Uint64(b[wtsInfoLogon:])); ft > filetimeEpoch {
		w.logon = (ft - filetimeEpoch) / 1e7
	}
	return w, nil
}

func wtsStateName(s uint32) string {
	if int(s) < len(wtsStates) {
		return wtsStates[s]
	}
	return "state " + strconv.FormatUint(uint64(s), 10)
}

// filetimeEpoch is the Unix epoch in FILETIME's 100 ns since 1601.
const filetimeEpoch = 116444736000000000

// wString is a UTF-16 string in b, to its first NUL.
func wString(b []byte) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		c := binary.LittleEndian.Uint16(b[i:])
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u))
}

// windowsLogon is a Windows session as a row says it: its user DOMAIN\user,
// its kind by its station (console, rdp), from the client's name and IPv4
// address where it has them.
func windowsLogon(w wtsInfo, client, address string) logon {
	l := logon{user: w.user, state: w.state, started: w.logon, session: strconv.FormatUint(uint64(w.id), 10)}
	if w.domain != "" && w.user != "" {
		l.user = w.domain + `\` + w.user
	}
	if w.station != "" {
		l.session += " (" + w.station + ")"
	}
	switch station := strings.ToLower(w.station); {
	case station == "console":
		l.kind = "console"
	case strings.HasPrefix(station, "rdp"):
		l.kind = "rdp"
	default:
		l.kind = station
	}
	l.from = client
	if address != "" {
		l.from = strings.TrimSpace(client + " (" + address + ")")
		if client == "" {
			l.from = address
		}
	}
	return l
}
