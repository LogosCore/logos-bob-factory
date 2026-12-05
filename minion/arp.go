package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// arp lists the host's neighbours, IPv4's (ARP) and IPv6's (NDP): each
// one's address, MAC, interface, state, and whether it is a router. On
// Linux from the kernel's neighbour table over netlink (RTM_GETNEIGH), as
// ip neigh shows it (entries that take no ARP left out); on Windows from
// iphlpapi's GetIpNetTable2, every entry.
func (r *runner) arp(t *task) {
	ns, err := hostNeighbors()
	if err != nil {
		r.end(t, false, nil, "neighbours: "+err.Error())
		return
	}
	r.sendTable(t, "Neighbours (ARP)", arpColumns, arpRows(ns, ifaceNames()))
}

type neighbor struct {
	addr    netip.Addr
	mac     string
	ifindex int
	state   string
	router  bool
}

var arpColumns = []protocol.TableColumn{
	textCol("address", "Address"), textCol("mac", "MAC"), textCol("interface", "Interface"), textCol("state", "State"),
	{Key: "router", Label: "Router", Type: protocol.FieldBool},
}

// arpRows are the neighbours as rows: IPv4 first, then by address and
// interface.
func arpRows(ns []neighbor, names map[int]string) [][]any {
	slices.SortStableFunc(ns, func(a, b neighbor) int {
		if a.addr.Is4() != b.addr.Is4() {
			if a.addr.Is4() {
				return -1
			}
			return 1
		}
		if c := a.addr.Compare(b.addr); c != 0 {
			return c
		}
		return a.ifindex - b.ifindex
	})
	rows := make([][]any, 0, len(ns))
	for _, n := range ns {
		iface := names[n.ifindex]
		if iface == "" && n.ifindex != 0 {
			iface = "interface " + strconv.Itoa(n.ifindex)
		}
		rows = append(rows, []any{n.addr.Unmap().String(), orNil(n.mac), orNil(iface), orNil(n.state), n.router})
	}
	return rows
}

// macText is a hardware address as text: "" for none, or all zeros (an
// entry not resolved).
func macText(b []byte) string {
	if len(b) == 0 || !slices.ContainsFunc(b, func(c byte) bool { return c != 0 }) {
		return ""
	}
	return net.HardwareAddr(b).String()
}

// Netlink, as a neighbour dump answers (host byte order: little-endian on
// BOB's targets).
const (
	nlmsgHdrLen = 16
	nlmsgError  = 2
	nlmsgDone   = 3
	rtmNewNeigh = 28
	ndmsgLen    = 12
	ndaDst      = 1
	ndaLLAddr   = 2
	nudNoARP    = 0x40
	ntfRouter   = 0x80
)

// nudStates name a neighbour's state bits (NUD_*), the first set one.
var nudStates = []struct {
	bit  uint16
	name string
}{{0x80, "PERMANENT"}, {0x02, "REACHABLE"}, {0x04, "STALE"}, {0x08, "DELAY"}, {0x10, "PROBE"}, {0x20, "FAILED"}, {0x01, "INCOMPLETE"}}

func align4(n int) int { return (n + 3) &^ 3 }

// parseNeighDump reads a netlink dump of RTM_NEWNEIGH messages to its
// NLMSG_DONE; an NLMSG_ERROR with an error is one.
func parseNeighDump(b []byte) ([]neighbor, error) {
	le := binary.LittleEndian
	var out []neighbor
	for len(b) >= nlmsgHdrLen {
		n := int(le.Uint32(b))
		if n < nlmsgHdrLen || n > len(b) {
			return nil, fmt.Errorf("netlink: a message of %d bytes in %d", n, len(b))
		}
		body := b[nlmsgHdrLen:n]
		switch le.Uint16(b[4:]) {
		case nlmsgDone:
			return out, nil
		case nlmsgError:
			if len(body) >= 4 {
				if e := int32(le.Uint32(body)); e != 0 {
					return nil, fmt.Errorf("netlink: error %d", -e)
				}
			}
		case rtmNewNeigh:
			if nb, ok := parseNdmsg(body); ok {
				out = append(out, nb)
			}
		}
		b = b[min(align4(n), len(b)):]
	}
	return out, nil
}

// parseNdmsg reads an ndmsg and its attributes: false for one with no
// address, or that takes no ARP.
func parseNdmsg(b []byte) (neighbor, bool) {
	le := binary.LittleEndian
	if len(b) < ndmsgLen {
		return neighbor{}, false
	}
	state := le.Uint16(b[8:])
	if state&nudNoARP != 0 {
		return neighbor{}, false
	}
	nb := neighbor{ifindex: int(int32(le.Uint32(b[4:]))), router: b[10]&ntfRouter != 0, state: "NONE"}
	for _, s := range nudStates {
		if state&s.bit != 0 {
			nb.state = s.name
			break
		}
	}
	for a := b[ndmsgLen:]; len(a) >= 4; {
		l := int(le.Uint16(a))
		if l < 4 || l > len(a) {
			break
		}
		data := a[4:l]
		switch le.Uint16(a[2:]) & 0x3fff {
		case ndaDst:
			nb.addr, _ = netip.AddrFromSlice(data)
		case ndaLLAddr:
			nb.mac = macText(data)
		}
		a = a[min(align4(l), len(a)):]
	}
	return nb, nb.addr.IsValid()
}

// MIB_IPNET_ROW2 (GetIpNetTable2's rows): 88 bytes, 8-aligned.
const (
	netRow2Size    = 88
	netRow2Addr    = 0
	netRow2IfIndex = 28
	netRow2Phys    = 40
	netRow2PhysLen = 72
	netRow2State   = 76
	netRow2Flags   = 80
)

// windowsNeighborStates name NL_NEIGHBOR_STATE's values.
var windowsNeighborStates = []string{"UNREACHABLE", "INCOMPLETE", "PROBE", "DELAY", "STALE", "REACHABLE", "PERMANENT"}

// parseNetTable2 reads a MIB_IPNET_TABLE2: its count, then its rows from 8.
func parseNetTable2(b []byte) ([]neighbor, error) {
	le := binary.LittleEndian
	if len(b) < 4 {
		return nil, errShortTable
	}
	n := int(le.Uint32(b))
	if len(b) < mibTable2Rows+n*netRow2Size {
		return nil, errShortTable
	}
	out := make([]neighbor, 0, n)
	for i := range n {
		r := b[mibTable2Rows+i*netRow2Size:][:netRow2Size]
		addr, ok := sockaddrInet(r[netRow2Addr:])
		if !ok {
			continue
		}
		state := "state " + strconv.FormatUint(uint64(le.Uint32(r[netRow2State:])), 10)
		if s := le.Uint32(r[netRow2State:]); int(s) < len(windowsNeighborStates) {
			state = windowsNeighborStates[s]
		}
		plen := min(int(le.Uint32(r[netRow2PhysLen:])), 32)
		out = append(out, neighbor{addr: addr, mac: macText(r[netRow2Phys : netRow2Phys+plen]), ifindex: int(le.Uint32(r[netRow2IfIndex:])),
			state: state, router: r[netRow2Flags]&1 != 0})
	}
	return out, nil
}
