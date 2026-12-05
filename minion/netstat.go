package main

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// netstat lists the host's sockets: TCP and UDP, IPv4 and IPv6, each with
// its local and remote address and port, its state (TCP's; a connected UDP
// socket ESTABLISHED), and the process that holds it where the minion may
// see it (on Linux, the processes of its own user unless it is root). Read
// from /proc on Linux (netstat_linux.go) and iphlpapi on Windows
// (netstat_windows.go).
func (r *runner) netstat(t *task) {
	socks, err := hostSockets()
	if err != nil {
		r.end(t, false, nil, "sockets: "+err.Error())
		return
	}
	names := map[int]string{}
	if procs, err := hostProcesses(); err == nil {
		for _, p := range procs {
			names[int(p.PID)] = p.Name
		}
	}
	r.sendTable(t, "Sockets", netstatColumns, netstatRows(socks, names))
}

// sock is one of the host's sockets: pid 0 where its process is not known.
type sock struct {
	proto  string // tcp, tcp6, udp, udp6
	local  netip.AddrPort
	remote netip.AddrPort
	state  string
	pid    int
}

var netstatColumns = []protocol.TableColumn{
	textCol("proto", "Proto"), textCol("local_address", "Local address"), intCol("local_port", "Local port"),
	textCol("remote_address", "Remote address"), intCol("remote_port", "Remote port"), textCol("state", "State"),
	intCol("pid", "PID"), textCol("process", "Process"),
}

// netstatRows are the sockets as rows, by protocol, then local port and
// address: a remote none listens or sends to (0.0.0.0:0) empty, an IPv4
// address mapped into IPv6 as the IPv4 one, a process not known empty.
func netstatRows(socks []sock, names map[int]string) [][]any {
	sort.SliceStable(socks, func(a, b int) bool {
		x, y := socks[a], socks[b]
		switch {
		case x.proto != y.proto:
			return x.proto < y.proto
		case x.local.Port() != y.local.Port():
			return x.local.Port() < y.local.Port()
		}
		return x.local.Addr().Less(y.local.Addr())
	})
	rows := make([][]any, 0, len(socks))
	for _, s := range socks {
		var remoteAddr, remotePort any
		if s.remote.Port() != 0 || !s.remote.Addr().IsUnspecified() {
			remoteAddr, remotePort = s.remote.Addr().Unmap().String(), int64(s.remote.Port())
		}
		var pid, process any
		if s.pid > 0 {
			pid = int64(s.pid)
			process = orNil(names[s.pid])
		}
		rows = append(rows, []any{s.proto, s.local.Addr().Unmap().String(), int64(s.local.Port()), remoteAddr, remotePort, orNil(s.state), pid, process})
	}
	return rows
}

// Linux's TCP states, by their number in /proc/net/tcp; Windows' by
// MIB_TCP_STATE's, the same names.
var (
	linuxTCPStates = map[string]string{"01": "ESTABLISHED", "02": "SYN_SENT", "03": "SYN_RECV", "04": "FIN_WAIT1", "05": "FIN_WAIT2",
		"06": "TIME_WAIT", "07": "CLOSE", "08": "CLOSE_WAIT", "09": "LAST_ACK", "0A": "LISTEN", "0B": "CLOSING", "0C": "NEW_SYN_RECV"}
	windowsTCPStates = []string{1: "CLOSE", 2: "LISTEN", 3: "SYN_SENT", 4: "SYN_RECV", 5: "ESTABLISHED", 6: "FIN_WAIT1", 7: "FIN_WAIT2",
		8: "CLOSE_WAIT", 9: "CLOSING", 10: "LAST_ACK", 11: "TIME_WAIT", 12: "DELETE_TCB"}
)

// procNetSocket is a socket as /proc/net/{tcp,udp}[6] has it, with its
// inode, which names it among a process's file descriptors.
type procNetSocket struct {
	sock
	inode string
}

// parseProcNet reads /proc/net/<proto>: a header line, then a socket a
// line: its local and remote address (hex, as the kernel holds it), state
// and inode. A UDP socket's state is ESTABLISHED once connected, none
// otherwise.
func parseProcNet(proto, text string) ([]procNetSocket, error) {
	var out []procNetSocket
	udp := strings.HasPrefix(proto, "udp")
	for i, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 10 {
			continue
		}
		local, err := procNetAddr(f[1])
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", proto, i, err)
		}
		remote, err := procNetAddr(f[2])
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", proto, i, err)
		}
		state := linuxTCPStates[strings.ToUpper(f[3])]
		if udp {
			state = ""
			if strings.ToUpper(f[3]) == "01" {
				state = "ESTABLISHED"
			}
		}
		out = append(out, procNetSocket{sock: sock{proto: proto, local: local, remote: remote, state: state}, inode: f[9]})
	}
	return out, nil
}

// procNetAddr reads an address as /proc/net has it: "0100007F:0035" for
// 127.0.0.1:53, each 32-bit word of the address in the host's byte order
// (little-endian on every architecture BOB builds for), the port in hex.
func procNetAddr(s string) (netip.AddrPort, error) {
	host, port, ok := strings.Cut(s, ":")
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("address %q", s)
	}
	b, err := hex.DecodeString(host)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return netip.AddrPort{}, fmt.Errorf("address %q", s)
	}
	for i := 0; i < len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	p, err := strconv.ParseUint(port, 16, 16)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("port %q", port)
	}
	addr, _ := netip.AddrFromSlice(b)
	return netip.AddrPortFrom(addr, uint16(p)), nil
}

// The rows of iphlpapi's owner tables, by kind: each table a count
// (uint32), then its rows.
const (
	tcp4RowSize = 24 // MIB_TCPROW_OWNER_PID: state, local addr, local port, remote addr, remote port, pid
	tcp6RowSize = 56 // MIB_TCP6ROW_OWNER_PID: local addr[16], scope, port, remote addr[16], scope, port, state, pid
	udp4RowSize = 12 // MIB_UDPROW_OWNER_PID: local addr, local port, pid
	udp6RowSize = 28 // MIB_UDP6ROW_OWNER_PID: local addr[16], scope, port, pid
)

var errShortTable = errors.New("the table is shorter than its count says")

// mibPort is a port as the owner tables keep it: in network order, in a
// DWORD's first two bytes.
func mibPort(b []byte) uint16 { return uint16(b[0])<<8 | uint16(b[1]) }

func mibAddr4(b []byte) netip.Addr { return netip.AddrFrom4([4]byte(b[:4])) }

func mibAddr16(b []byte) netip.Addr { return netip.AddrFrom16([16]byte(b[:16])) }

// parseMIBTable reads one of iphlpapi's owner tables (GetExtendedTcpTable's
// TCP_TABLE_OWNER_PID_ALL, GetExtendedUdpTable's UDP_TABLE_OWNER_PID) for
// proto: tcp, tcp6, udp or udp6.
func parseMIBTable(proto string, b []byte) ([]sock, error) {
	if len(b) < 4 {
		return nil, errShortTable
	}
	n := int(binary.LittleEndian.Uint32(b))
	size := map[string]int{"tcp": tcp4RowSize, "tcp6": tcp6RowSize, "udp": udp4RowSize, "udp6": udp6RowSize}[proto]
	if size == 0 {
		return nil, fmt.Errorf("no table of %s", proto)
	}
	if n < 0 || len(b) < 4+n*size {
		return nil, errShortTable
	}
	u32 := func(r []byte, at int) uint32 { return binary.LittleEndian.Uint32(r[at:]) }
	state := func(n uint32) string {
		if int(n) < len(windowsTCPStates) {
			return windowsTCPStates[n]
		}
		return "state " + strconv.FormatUint(uint64(n), 10)
	}
	out := make([]sock, 0, n)
	for i := range n {
		r := b[4+i*size : 4+(i+1)*size]
		s := sock{proto: proto}
		switch proto {
		case "tcp":
			s.state = state(u32(r, 0))
			s.local = netip.AddrPortFrom(mibAddr4(r[4:]), mibPort(r[8:]))
			s.remote = netip.AddrPortFrom(mibAddr4(r[12:]), mibPort(r[16:]))
			s.pid = int(u32(r, 20))
		case "tcp6":
			s.local = netip.AddrPortFrom(mibAddr16(r[0:]), mibPort(r[20:]))
			s.remote = netip.AddrPortFrom(mibAddr16(r[24:]), mibPort(r[44:]))
			s.state = state(u32(r, 48))
			s.pid = int(u32(r, 52))
		case "udp":
			s.local = netip.AddrPortFrom(mibAddr4(r[0:]), mibPort(r[4:]))
			s.remote = netip.AddrPortFrom(netip.IPv4Unspecified(), 0)
			s.pid = int(u32(r, 8))
		case "udp6":
			s.local = netip.AddrPortFrom(mibAddr16(r[0:]), mibPort(r[20:]))
			s.remote = netip.AddrPortFrom(netip.IPv6Unspecified(), 0)
			s.pid = int(u32(r, 24))
		}
		out = append(out, s)
	}
	return out, nil
}
