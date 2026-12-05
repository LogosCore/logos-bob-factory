package main

import (
	"encoding/binary"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

var le = binary.LittleEndian

// eqRows compares rows cell by cell.
func eqRows(a, b [][]any) bool {
	return slices.EqualFunc(a, b, func(x, y []any) bool { return slices.Equal(x, y) })
}

// hostTables: the host has what these commands read (BOB's targets do).
func hostTables(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" && !onWindows {
		t.Skip("Linux and Windows")
	}
}

// logRows shows a table's first rows (go test -v), to hold them against
// the host's own tools.
func logRows(t *testing.T, rows [][]any) {
	t.Helper()
	t.Logf("%d rows", len(rows))
	for _, r := range rows[:min(len(rows), 15)] {
		t.Logf("%v", r)
	}
}

// IPv4 routes: addresses and masks in the host's byte order, flags named;
// IPv6 ones in network order.
func TestParseProcRoutes(t *testing.T) {
	v4 := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"wlan0\t00000000\t0100A8C0\t0003\t0\t0\t600\t00000000\t0\t0\t0\n" +
		"virbr\t000A0A0A\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n"
	rs, err := parseProcRoute(v4)
	if err != nil {
		t.Fatal(err)
	}
	v6 := "fe800000000000000000000000000000 40 00000000000000000000000000000000 00 00000000000000000000000000000000 00000100 00000001 00000000 00000001 eth0\n" +
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000001 00000000 00450003 eth0\n"
	r6, err := parseProcIPv6Route(v6)
	if err != nil {
		t.Fatal(err)
	}
	got := routeRows(append(rs, r6...))
	want := [][]any{
		{"0.0.0.0/0", "192.168.0.1", "wlan0", int64(600), "up, gateway"},
		{"10.10.10.0/24", nil, "virbr", int64(0), "up"},
		{"::/0", "fe80::1", "eth0", int64(1024), "up, gateway, default, addrconf, expires"},
		{"fe80::/64", nil, "eth0", int64(256), "up"},
	}
	if !eqRows(got, want) {
		t.Fatalf("rows\n%v\nwant\n%v", got, want)
	}
	if _, err := parseProcRoute("h\neth0 zz 0 0 0 0 0 0\n"); err == nil {
		t.Fatal("a destination that is no hex read")
	}
}

// sockaddr is a SOCKADDR_INET of 28 bytes for addr.
func sockaddr(addr string) []byte {
	b := make([]byte, 28)
	a := netip.MustParseAddr(addr)
	if a.Is4() {
		le.PutUint16(b, 2)
		copy(b[4:], a.AsSlice())
	} else {
		le.PutUint16(b, 23)
		copy(b[8:], a.AsSlice())
	}
	return b
}

// mibTable is a MIB_*_TABLE2: its count, padding to 8, its rows.
func mibTable(rows ...[]byte) []byte {
	b := make([]byte, 8)
	le.PutUint32(b, uint32(len(rows)))
	for _, r := range rows {
		b = append(b, r...)
	}
	return b
}

func TestParseForwardTable2(t *testing.T) {
	row := func(dest string, bits byte, hop string, idx, metric, proto uint32, loopback bool) []byte {
		r := make([]byte, forwardRow2Size)
		le.PutUint32(r[forwardRow2IfIndex:], idx)
		copy(r[forwardRow2Dest:], sockaddr(dest))
		r[forwardRow2DestBits] = bits
		copy(r[forwardRow2NextHop:], sockaddr(hop))
		le.PutUint32(r[forwardRow2Metric:], metric)
		le.PutUint32(r[forwardRow2Protocol:], proto)
		if loopback {
			r[forwardRow2Loopback] = 1
		}
		return r
	}
	b := mibTable(row("0.0.0.0", 0, "10.10.20.1", 4, 0, 3, false), row("::1", 128, "::", 1, 256, 2, true),
		row("10.10.20.0", 24, "0.0.0.0", 9, 256, 99, false))
	rs, err := parseForwardTable2(b, map[int]string{4: "Ethernet", 1: "Loopback Pseudo-Interface 1"})
	if err != nil {
		t.Fatal(err)
	}
	want := [][]any{
		{"0.0.0.0/0", "10.10.20.1", "Ethernet", int64(0), "static"},
		{"10.10.20.0/24", nil, "interface 9", int64(256), "protocol 99"},
		{"::1/128", nil, "Loopback Pseudo-Interface 1", int64(256), "local, loopback"},
	}
	if got := routeRows(rs); !eqRows(got, want) {
		t.Fatalf("rows\n%v\nwant\n%v", got, want)
	}
	if _, err := parseForwardTable2(b[:len(b)-1], nil); err == nil {
		t.Fatal("a table shorter than its count read")
	}
}

// nlmsg is a netlink message of typ around body, padded to 4.
func nlmsg(typ uint16, body []byte) []byte {
	b := make([]byte, 16, 16+len(body)+3)
	le.PutUint32(b, uint32(16+len(body)))
	le.PutUint16(b[4:], typ)
	b = append(b, body...)
	return append(b, make([]byte, align4(len(b))-len(b))...)
}

func ndmsg(ifindex int32, state uint16, flags byte, attrs ...[]byte) []byte {
	b := make([]byte, ndmsgLen)
	le.PutUint32(b[4:], uint32(ifindex))
	le.PutUint16(b[8:], state)
	b[10] = flags
	for _, a := range attrs {
		b = append(b, a...)
	}
	return b
}

func rtattr(typ uint16, data []byte) []byte {
	b := make([]byte, 4, 4+len(data)+3)
	le.PutUint16(b, uint16(4+len(data)))
	le.PutUint16(b[2:], typ)
	b = append(b, data...)
	return append(b, make([]byte, align4(len(b))-len(b))...)
}

// A neighbour dump: its entries to NLMSG_DONE, a NOARP one left out, a
// router marked, an all-zero MAC empty; an error is one.
func TestParseNeighDump(t *testing.T) {
	mac := []byte{0xde, 0xad, 0xbe, 0xef, 0, 1}
	dump := append(append(append(append(
		nlmsg(rtmNewNeigh, ndmsg(2, 0x02, 0, rtattr(ndaDst, []byte{192, 168, 0, 1}), rtattr(ndaLLAddr, mac))),
		nlmsg(rtmNewNeigh, ndmsg(2, nudNoARP, 0, rtattr(ndaDst, []byte{224, 0, 0, 1})))...),
		nlmsg(rtmNewNeigh, ndmsg(3, 0x04, ntfRouter, rtattr(ndaDst, netip.MustParseAddr("fe80::1").AsSlice()), rtattr(ndaLLAddr, mac)))...),
		nlmsg(rtmNewNeigh, ndmsg(7, 0x20, 0, rtattr(ndaDst, []byte{10, 0, 0, 9}), rtattr(ndaLLAddr, make([]byte, 6))))...),
		nlmsg(nlmsgDone, make([]byte, 4))...)
	ns, err := parseNeighDump(dump)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]any{
		{"10.0.0.9", nil, "interface 7", "FAILED", false},
		{"192.168.0.1", "de:ad:be:ef:00:01", "eth0", "REACHABLE", false},
		{"fe80::1", "de:ad:be:ef:00:01", "wlan0", "STALE", true},
	}
	if got := arpRows(ns, map[int]string{2: "eth0", 3: "wlan0"}); !eqRows(got, want) {
		t.Fatalf("rows\n%v\nwant\n%v", got, want)
	}
	errMsg := make([]byte, 4)
	le.PutUint32(errMsg, uint32(0xffffffff-12)) // -13, EACCES
	if _, err := parseNeighDump(nlmsg(nlmsgError, errMsg)); err == nil || !strings.Contains(err.Error(), "13") {
		t.Fatalf("an error: %v", err)
	}
}

func TestParseNetTable2(t *testing.T) {
	row := func(addr string, idx uint32, mac []byte, state uint32, router bool) []byte {
		r := make([]byte, netRow2Size)
		copy(r[netRow2Addr:], sockaddr(addr))
		le.PutUint32(r[netRow2IfIndex:], idx)
		copy(r[netRow2Phys:], mac)
		le.PutUint32(r[netRow2PhysLen:], uint32(len(mac)))
		le.PutUint32(r[netRow2State:], state)
		if router {
			r[netRow2Flags] = 1
		}
		return r
	}
	b := mibTable(row("10.10.20.1", 4, []byte{0, 0x15, 0x5d, 1, 2, 3}, 5, true), row("ff02::16", 4, []byte{0x33, 0x33, 0, 0, 0, 0x16}, 6, false),
		row("10.10.20.7", 4, nil, 0, false))
	ns, err := parseNetTable2(b)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]any{
		{"10.10.20.1", "00:15:5d:01:02:03", "Ethernet", "REACHABLE", true},
		{"10.10.20.7", nil, "Ethernet", "UNREACHABLE", false},
		{"ff02::16", "33:33:00:00:00:16", "Ethernet", "PERMANENT", false},
	}
	if got := arpRows(ns, map[int]string{4: "Ethernet"}); !eqRows(got, want) {
		t.Fatalf("rows\n%v\nwant\n%v", got, want)
	}
}

// logind's sessions: a user's with its seat, service and start; a remote
// one with its host; a greeter's left out.
func TestParseLogindSession(t *testing.T) {
	desk := "# This is private data. Do not parse.\nUID=1000\nUSER=user\nACTIVE=1\nSTATE=active\nREMOTE=0\nTYPE=x11\nCLASS=user\n" +
		"SEAT=seat0\nTTY=tty2\nSERVICE=sddm\nLEADER=4559\nREALTIME=1794152061536286\n"
	l, ok := parseLogindSession("3", desk)
	if !ok || l != (logon{user: "user", session: "3 (tty2)", kind: "x11 via sddm", state: "active", started: 1794152061, pid: 4559}) {
		t.Fatalf("a desktop's: %+v %v", l, ok)
	}
	ssh := "USER=ops\nSTATE=online\nREMOTE=1\nREMOTE_HOST=10.0.0.9\nTYPE=tty\nCLASS=user\nSERVICE=sshd\nLEADER=900\n"
	if l, ok := parseLogindSession("c7", ssh); !ok || l.from != "10.0.0.9" || l.session != "c7" || l.kind != "tty via sshd" || l.started != 0 {
		t.Fatalf("an SSH one: %+v", l)
	}
	if _, ok := parseLogindSession("c1", "USER=sddm\nCLASS=greeter\n"); ok {
		t.Fatal("a greeter's listed")
	}
}

// utmp's USER_PROCESS records, in both of glibc's layouts.
func TestParseUtmp(t *testing.T) {
	for _, l := range []utmpLayout{utmp384, utmp400} {
		rec := func(typ int16, line, user, host string, pid int32, sec int64) []byte {
			b := make([]byte, l.size)
			le.PutUint16(b, uint16(typ))
			le.PutUint32(b[4:], uint32(pid))
			copy(b[8:40], line)
			copy(b[44:76], user)
			copy(b[76:332], host)
			if l.tv64 {
				le.PutUint64(b[l.tv:], uint64(sec))
			} else {
				le.PutUint32(b[l.tv:], uint32(sec))
			}
			return b
		}
		b := append(append(rec(2, "~", "reboot", "6.18", 0, 1), rec(utmpUserProcess, "pts/0", "user", "10.0.0.9", 4242, 1794152061)...),
			rec(8, "pts/1", "", "", 1, 2)...)
		got := parseUtmp(b, l)
		want := []logon{{user: "user", session: "pts/0", kind: "tty", from: "10.0.0.9", started: 1794152061, pid: 4242}}
		if !slices.Equal(got, want) {
			t.Fatalf("%d bytes: %+v", l.size, got)
		}
	}
}

// putW writes s as UTF-16 at b.
func putW(b []byte, s string) {
	for i, c := range utf16.Encode([]rune(s)) {
		le.PutUint16(b[2*i:], c)
	}
}

func TestParseWTSInfo(t *testing.T) {
	b := make([]byte, wtsInfoSize)
	le.PutUint32(b[wtsInfoState:], 0)
	le.PutUint32(b[wtsInfoID:], 2)
	putW(b[wtsInfoStation:], "RDP-Tcp#3")
	putW(b[wtsInfoDomain:], "WIN11LAB")
	putW(b[wtsInfoUser:], "user")
	le.PutUint64(b[wtsInfoLogon:], uint64(filetimeEpoch+1794152061*1e7))
	w, err := parseWTSInfo(b)
	if err != nil {
		t.Fatal(err)
	}
	got := windowsLogon(w, "LAPTOP", "10.10.20.5")
	want := logon{user: `WIN11LAB\user`, session: "2 (RDP-Tcp#3)", kind: "rdp", state: "active", from: "LAPTOP (10.10.20.5)", started: 1794152061}
	if got != want {
		t.Fatalf("%+v\nwant %+v", got, want)
	}
	le.PutUint32(b[wtsInfoState:], 4)
	putW(b[wtsInfoStation:], "Console\x00\x00\x00")
	w, _ = parseWTSInfo(b)
	if got := windowsLogon(w, "", ""); got.kind != "console" || got.state != "disconnected" || got.from != "" {
		t.Fatalf("the console: %+v", got)
	}
	if _, err := parseWTSInfo(b[:100]); err == nil {
		t.Fatal("a short WTSINFO read")
	}
}

func TestParseSoftware(t *testing.T) {
	dpkg := "Package: bash\nStatus: install ok installed\nInstalled-Size: 7000\nMaintainer: Matthias Klose <doko@debian.org>\n" +
		"Architecture: amd64\nVersion: 5.2.15-2+b7\nDescription: GNU Bourne Again SHell\n Bash is an sh-compatible shell.\n\n" +
		"Package: gone\nStatus: deinstall ok config-files\nVersion: 1\n\n"
	apk := "C:Q1abc=\nP:musl\nV:1.2.5-r0\nA:x86_64\nS:400000\nI:600000\nT:the musl c library\nm:Natanael Copa <ncopa@alpinelinux.org>\n\n"
	pac := "%NAME%\n7zip\n\n%VERSION%\n26.03-1\n\n%ARCH%\nx86_64\n\n%INSTALLDATE%\n1794151453\n\n%PACKAGER%\nGeorge Rawlinson <g@a.org>\n\n%SIZE%\n6783359\n\n%LICENSE%\nLGPL\nBSD\n"
	rpm := "bash\t5.2.26-3.fc40\tx86_64\tFedora Project\t1794151453\t8000000\ngpg-pubkey\tabc-def\t(none)\t(none)\t1794151453\t0\n"
	ps := parseDpkgStatus(dpkg)
	ps = append(ps, parseApkInstalled(apk)...)
	if p, ok := parsePacmanDesc(pac); ok {
		ps = append(ps, p)
	}
	ps = append(ps, parseRpmQuery(rpm)...)
	d := day(1794151453)
	want := [][]any{
		{"7zip", "26.03-1", "George Rawlinson <g@a.org>", "x86_64", d, int64(6783359), "pacman"},
		{"bash", "5.2.15-2+b7", "Matthias Klose <doko@debian.org>", "amd64", nil, int64(7000 << 10), "dpkg"},
		{"bash", "5.2.26-3.fc40", "Fedora Project", "x86_64", d, int64(8000000), "rpm"},
		{"gpg-pubkey", "abc-def", nil, nil, d, int64(0), "rpm"},
		{"musl", "1.2.5-r0", "Natanael Copa <ncopa@alpinelinux.org>", "x86_64", nil, int64(600000), "apk"},
	}
	if got := softwareRows(ps); !eqRows(got, want) {
		t.Fatalf("rows\n%v\nwant\n%v", got, want)
	}
	if windowsDay("20241205") != "2024.12.05" || windowsDay("2024125") != "" || windowsDay("") != "" {
		t.Fatal("windowsDay")
	}
}

func TestRoutesOp(t *testing.T) {
	hostTables(t)
	_, task := runOp(t, opRoutes, nil)
	head, rows := tabled(t, task)
	if keys(head.Columns) != "destination,gateway,interface,metric,flags" || len(rows) == 0 {
		t.Fatalf("%s, %d rows", keys(head.Columns), len(rows))
	}
	logRows(t, rows)
	for _, r := range rows {
		if _, err := netip.ParsePrefix(r[0].(string)); err != nil {
			t.Fatalf("a destination: %v", r)
		}
	}
}

func TestArpOp(t *testing.T) {
	hostTables(t)
	_, task := runOp(t, opArp, nil)
	head, rows := tabled(t, task)
	if keys(head.Columns) != "address,mac,interface,state,router" {
		t.Fatalf("columns %s", keys(head.Columns))
	}
	logRows(t, rows)
	for _, r := range rows {
		if _, err := netip.ParseAddr(r[0].(string)); err != nil {
			t.Fatalf("an address: %v", r)
		}
	}
}

func TestLogonsOp(t *testing.T) {
	hostTables(t)
	_, task := runOp(t, opLogons, nil)
	if !task.ok && strings.Contains(task.err, "neither") {
		t.Skip(task.err)
	}
	head, rows := tabled(t, task)
	if keys(head.Columns) != "user,session,type,state,from,started,pid" {
		t.Fatalf("columns %s", keys(head.Columns))
	}
	logRows(t, rows)
}

func TestSoftwareOp(t *testing.T) {
	hostTables(t)
	_, task := runOp(t, opSoftware, nil)
	if !task.ok && strings.Contains(task.err, "no package database") {
		t.Skip(task.err)
	}
	head, rows := tabled(t, task)
	if keys(head.Columns) != "name,version,publisher,arch,installed,size,source" || len(rows) == 0 {
		t.Fatalf("%s, %d rows", keys(head.Columns), len(rows))
	}
	logRows(t, rows)
}
