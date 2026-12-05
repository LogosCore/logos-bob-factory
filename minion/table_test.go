package main

import (
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// tabled is a table task's table, its parts read as core reads them: each
// named, checked, a later one's rows against the first's columns.
func tabled(t *testing.T, task *task) (protocol.Table, [][]any) {
	t.Helper()
	if !task.ok {
		t.Fatalf("the task failed: %s", task.err)
	}
	var head protocol.Table
	var rows [][]any
	for i, chunk := range task.chunks {
		named, err := protocol.NamedResultData(protocol.ResultTable, chunk)
		if err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
		p, err := protocol.ReadTable(uint64(i), named)
		if err != nil {
			t.Fatalf("part %d does not fit table: %v", i, err)
		}
		if i == 0 {
			head = *p
		} else if err := head.CheckRows(p.Rows); err != nil {
			t.Fatalf("part %d against the columns: %v", i, err)
		}
		rows = append(rows, p.Rows...)
	}
	return head, rows
}

func keys(cols []protocol.TableColumn) string {
	var out []string
	for _, c := range cols {
		out = append(out, c.Key)
	}
	return strings.Join(out, ",")
}

// The first part has the title and the columns; the rows come in parts of
// at most the budget, a row each at least, a text cell cut to half of it.
func TestTableParts(t *testing.T) {
	cols := []protocol.TableColumn{textCol("name", "Name"), intCol("n", "N")}
	var rows [][]any
	for i := range 50 {
		rows = append(rows, []any{strings.Repeat("x", 40), int64(i)})
	}
	rows = append(rows, []any{strings.Repeat("y", 5000), nil})
	parts := tableParts("T", cols, rows, 600)
	if len(parts) < 3 || parts[0].Title != "T" || len(parts[0].Columns) != 2 {
		t.Fatalf("%d parts, the first %+v", len(parts), parts[0].Columns)
	}
	total := 0
	for i, p := range parts {
		b, err := protocol.WireResultData(p)
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 && (p.Title != "" || p.Columns != nil) {
			t.Fatalf("part %d has the head", i)
		}
		if len(b) > 600+64 {
			t.Fatalf("part %d: %d bytes", i, len(b))
		}
		total += len(p.Rows)
	}
	if last := parts[len(parts)-1].Rows; total != 51 || len(last[len(last)-1][0].(string)) > 300 {
		t.Fatalf("%d rows; the long one not cut", total)
	}
	if empty := tableParts("", cols, nil, 600); len(empty) != 1 || len(empty[0].Columns) != 2 || empty[0].Rows != nil {
		t.Fatalf("no rows: %+v", empty)
	}
}

// Names and values by name, a Windows drive's "=C:" as it is, a value with
// "=" in it whole.
func TestEnvRows(t *testing.T) {
	got := envRows([]string{"PATH=/bin", "=C:=C:\\Users", "a=b=c", "noequals", "Home=x"})
	want := [][]any{{"=C:", `C:\Users`}, {"a", "b=c"}, {"Home", "x"}, {"noequals", nil}, {"PATH", "/bin"}}
	if !slices.EqualFunc(got, want, func(a, b []any) bool { return slices.Equal(a, b) }) {
		t.Fatalf("rows %v", got)
	}
}

func TestEnvOp(t *testing.T) {
	t.Setenv("BOB_TABLE_TEST", "a=b c")
	_, task := runOp(t, opEnv, nil)
	head, rows := tabled(t, task)
	if head.Title != "Environment" || keys(head.Columns) != "name,value" {
		t.Fatalf("head %+v", head)
	}
	if !slices.ContainsFunc(rows, func(r []any) bool { return r[0] == "BOB_TABLE_TEST" && r[1] == "a=b c" }) {
		t.Fatalf("the variable set is not listed (%d rows)", len(rows))
	}
}

func TestIfacesOp(t *testing.T) {
	list, err := net.Interfaces()
	if err != nil {
		t.Skip(err)
	}
	_, task := runOp(t, opIfaces, nil)
	head, rows := tabled(t, task)
	if keys(head.Columns) != "name,index,mac,addresses,mtu,flags" || len(rows) != len(list) {
		t.Fatalf("%s, %d rows for %d interfaces", keys(head.Columns), len(rows), len(list))
	}
	if runtime.GOOS == "linux" {
		i := slices.IndexFunc(rows, func(r []any) bool { return r[0] == "lo" })
		if i < 0 || !strings.Contains(rows[i][3].(string), "127.0.0.1/8") || rows[i][2] != nil || !strings.Contains(rows[i][5].(string), "loopback") {
			t.Fatalf("the loopback: %v", rows[i])
		}
	}
}

// A listener of the minion's own, and a connection to it: listed with
// their state and this process.
func TestNetstatOp(t *testing.T) {
	if runtime.GOOS != "linux" && !onWindows {
		t.Skip("sockets: Linux and Windows")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	port := int64(ln.Addr().(*net.TCPAddr).Port)
	_, task := runOp(t, opNetstat, nil)
	head, rows := tabled(t, task)
	if keys(head.Columns) != "proto,local_address,local_port,remote_address,remote_port,state,pid,process" {
		t.Fatalf("columns %s", keys(head.Columns))
	}
	me := int64(os.Getpid())
	// As core reads them: a positive integer comes as an unsigned one.
	num := func(v any) int64 { n, _ := protocol.CellInt(v); return n }
	listening := slices.ContainsFunc(rows, func(r []any) bool {
		return r[0] == "tcp" && r[1] == "127.0.0.1" && num(r[2]) == port && r[3] == nil && r[5] == "LISTEN" && num(r[6]) == me && r[7] != nil
	})
	connected := slices.ContainsFunc(rows, func(r []any) bool {
		return r[0] == "tcp" && r[3] == "127.0.0.1" && num(r[4]) == port && r[5] == "ESTABLISHED" && num(r[6]) == me
	})
	if !listening || !connected {
		t.Fatalf("listening %v, connected %v: %d rows", listening, connected, len(rows))
	}
}

// /proc/net's lines: addresses in the host's byte order, a TCP state by
// number, a UDP socket's ESTABLISHED once connected; the header skipped.
func TestParseProcNet(t *testing.T) {
	tcp := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:0035 00000000:0000 0A 00000000:00000000 00:00000000 00000000   101        0 23456 1 0000000000000000 100 0 0 10 0\n" +
		"   1: 0100007F:A1B2 0201A8C0:01BB 01 00000000:00000000 00:00000000 00000000  1000        0 34567 1 0000000000000000 20 4 30 10 -1\n"
	socks, err := parseProcNet("tcp", tcp)
	if err != nil || len(socks) != 2 {
		t.Fatalf("%v %v", socks, err)
	}
	if s := socks[0]; s.local.String() != "127.0.0.1:53" || s.state != "LISTEN" || s.inode != "23456" || !s.remote.Addr().IsUnspecified() {
		t.Fatalf("a listener %+v", s)
	}
	if s := socks[1]; s.local.Port() != 0xA1B2 || s.remote.String() != "192.168.1.2:443" || s.state != "ESTABLISHED" {
		t.Fatalf("a connection %+v", s)
	}
	tcp6 := "header\n   0: 00000000000000000000000001000000:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 777 1\n"
	socks, err = parseProcNet("tcp6", tcp6)
	if err != nil || socks[0].local.String() != "[::1]:8080" {
		t.Fatalf("tcp6: %v %v", socks, err)
	}
	udp := "header\n 1: 00000000:0044 00000000:0000 07 00000000:00000000 00:00000000 00000000 0 0 88 2\n" +
		" 2: 0100007F:9999 0100007F:0035 01 00000000:00000000 00:00000000 00000000 0 0 89 2\n"
	socks, err = parseProcNet("udp", udp)
	if err != nil || socks[0].state != "" || socks[1].state != "ESTABLISHED" {
		t.Fatalf("udp: %+v %v", socks, err)
	}
	if _, err := parseProcNet("tcp", "h\n 0: zz:0035 00000000:0000 0A a b c d e 1\n"); err == nil {
		t.Fatal("an address that is no hex read")
	}
}

// iphlpapi's owner tables: a count, then rows of their kind's size, ports
// in network order, addresses as they are.
func TestParseMIBTable(t *testing.T) {
	le := binary.LittleEndian
	row := func(size int) []byte { return make([]byte, size) }
	port := func(b []byte, p uint16) { b[0], b[1] = byte(p>>8), byte(p) }

	tcp := row(tcp4RowSize)
	le.PutUint32(tcp[0:], 5)
	copy(tcp[4:], []byte{10, 0, 0, 5})
	port(tcp[8:], 3389)
	copy(tcp[12:], []byte{10, 0, 0, 9})
	port(tcp[16:], 51000)
	le.PutUint32(tcp[20:], 1234)
	tcp6 := row(tcp6RowSize)
	copy(tcp6[0:], netip.MustParseAddr("fe80::1").AsSlice())
	port(tcp6[20:], 445)
	le.PutUint32(tcp6[48:], 2)
	le.PutUint32(tcp6[52:], 4)
	udp := row(udp4RowSize)
	port(udp[4:], 137)
	le.PutUint32(udp[8:], 4)
	udp6 := row(udp6RowSize)
	copy(udp6[0:], netip.IPv6Loopback().AsSlice())
	port(udp6[20:], 5353)
	le.PutUint32(udp6[24:], 900)
	table := func(rows ...[]byte) []byte {
		b := binary.LittleEndian.AppendUint32(nil, uint32(len(rows)))
		for _, r := range rows {
			b = append(b, r...)
		}
		return b
	}
	for _, c := range []struct {
		proto string
		b     []byte
		want  sock
	}{
		{"tcp", table(tcp), sock{proto: "tcp", local: netip.MustParseAddrPort("10.0.0.5:3389"), remote: netip.MustParseAddrPort("10.0.0.9:51000"), state: "ESTABLISHED", pid: 1234}},
		{"tcp6", table(tcp6), sock{proto: "tcp6", local: netip.MustParseAddrPort("[fe80::1]:445"), remote: netip.MustParseAddrPort("[::]:0"), state: "LISTEN", pid: 4}},
		{"udp", table(udp), sock{proto: "udp", local: netip.MustParseAddrPort("0.0.0.0:137"), remote: netip.MustParseAddrPort("0.0.0.0:0"), pid: 4}},
		{"udp6", table(udp6), sock{proto: "udp6", local: netip.MustParseAddrPort("[::1]:5353"), remote: netip.MustParseAddrPort("[::]:0"), pid: 900}},
	} {
		got, err := parseMIBTable(c.proto, c.b)
		if err != nil || len(got) != 1 || got[0] != c.want {
			t.Errorf("%s: %+v %v, want %+v", c.proto, got, err, c.want)
		}
	}
	if _, err := parseMIBTable("tcp", table(tcp)[:20]); err == nil {
		t.Fatal("a table shorter than its count read")
	}
}

// Rows by protocol, then local port; an unspecified remote empty, an
// IPv4-mapped address as IPv4, an unknown process empty.
func TestNetstatRows(t *testing.T) {
	socks := []sock{
		{proto: "tcp", local: netip.MustParseAddrPort("0.0.0.0:443"), remote: netip.MustParseAddrPort("0.0.0.0:0"), state: "LISTEN", pid: 7},
		{proto: "tcp", local: netip.MustParseAddrPort("10.0.0.1:22"), remote: netip.MustParseAddrPort("10.0.0.9:50000"), state: "ESTABLISHED"},
		{proto: "tcp6", local: netip.MustParseAddrPort("[::ffff:127.0.0.1]:80"), remote: netip.MustParseAddrPort("[::]:0"), state: "LISTEN", pid: 8},
	}
	rows := netstatRows(socks, map[int]string{7: "nginx"})
	want := [][]any{
		{"tcp", "10.0.0.1", int64(22), "10.0.0.9", int64(50000), "ESTABLISHED", nil, nil},
		{"tcp", "0.0.0.0", int64(443), nil, nil, "LISTEN", int64(7), "nginx"},
		{"tcp6", "127.0.0.1", int64(80), nil, nil, "LISTEN", int64(8), nil},
	}
	if !slices.EqualFunc(rows, want, func(a, b []any) bool { return slices.Equal(a, b) }) {
		t.Fatalf("rows %v", rows)
	}
}
