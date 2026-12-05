package main

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/bits"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// routes lists the host's routing table, IPv4 and IPv6: each route's
// destination, gateway (empty for one on the link), interface, metric and
// flags. On Linux from /proc/net/route and /proc/net/ipv6_route (the main
// table's IPv4 routes; every table's IPv6 ones, the local table's too); on
// Windows from iphlpapi's GetIpForwardTable2, the metric the route's own
// (route print adds the interface's), the flags its protocol.
func (r *runner) routes(t *task) {
	rs, err := hostRoutes()
	if err != nil {
		r.end(t, false, nil, "routes: "+err.Error())
		return
	}
	r.sendTable(t, "Routes", routeColumns, routeRows(rs))
}

// route is one of the host's routes: gateway invalid or unspecified for one
// on the link.
type route struct {
	dest    netip.Prefix
	gateway netip.Addr
	iface   string
	metric  int64
	flags   string
}

var routeColumns = []protocol.TableColumn{
	textCol("destination", "Destination"), textCol("gateway", "Gateway"), textCol("interface", "Interface"),
	intCol("metric", "Metric"), textCol("flags", "Flags"),
}

// routeRows are the routes as rows: IPv4 first, then by destination, its
// prefix length and metric.
func routeRows(rs []route) [][]any {
	slices.SortStableFunc(rs, func(a, b route) int {
		if a.dest.Addr().Is4() != b.dest.Addr().Is4() {
			if a.dest.Addr().Is4() {
				return -1
			}
			return 1
		}
		if c := a.dest.Addr().Compare(b.dest.Addr()); c != 0 {
			return c
		}
		if c := a.dest.Bits() - b.dest.Bits(); c != 0 {
			return c
		}
		return int(min(max(a.metric-b.metric, -1), 1))
	})
	rows := make([][]any, 0, len(rs))
	for _, x := range rs {
		var gw any
		if x.gateway.IsValid() && !x.gateway.IsUnspecified() {
			gw = x.gateway.Unmap().String()
		}
		rows = append(rows, []any{x.dest.String(), gw, orNil(x.iface), x.metric, orNil(x.flags)})
	}
	return rows
}

// Linux's route flags (RTF_*), IPv4's and IPv6's, as the flags column
// names them.
var linuxRouteFlags = []struct {
	bit  uint32
	name string
}{
	{0x1, "up"}, {0x2, "gateway"}, {0x4, "host"}, {0x10, "dynamic"}, {0x20, "modified"}, {0x200, "reject"},
	{0x10000, "default"}, {0x40000, "addrconf"}, {0x100000, "anycast"}, {0x400000, "expires"}, {0x1000000, "cache"},
	{0x80000000, "local"},
}

func linuxRouteFlagNames(f uint32) string {
	var names []string
	for _, x := range linuxRouteFlags {
		if f&x.bit != 0 {
			names = append(names, x.name)
		}
	}
	return strings.Join(names, ", ")
}

// procNetIPv4 reads an IPv4 address as /proc/net/route has it: 8 hex
// digits in the host's byte order (little-endian on BOB's targets).
func procNetIPv4(s string) (netip.Addr, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 4 {
		return netip.Addr{}, fmt.Errorf("address %q", s)
	}
	return netip.AddrFrom4([4]byte{b[3], b[2], b[1], b[0]}), nil
}

// parseProcRoute reads /proc/net/route: a header line, then a route a line:
// interface, destination, gateway, flags, refcnt, use, metric, mask.
func parseProcRoute(text string) ([]route, error) {
	var out []route
	for i, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 8 {
			continue
		}
		dest, err := procNetIPv4(f[1])
		if err != nil {
			return nil, fmt.Errorf("route line %d: %w", i, err)
		}
		gw, err := procNetIPv4(f[2])
		if err != nil {
			return nil, fmt.Errorf("route line %d: %w", i, err)
		}
		mask, err := procNetIPv4(f[7])
		if err != nil {
			return nil, fmt.Errorf("route line %d: %w", i, err)
		}
		flags, _ := strconv.ParseUint(f[3], 16, 32)
		metric, _ := strconv.ParseInt(f[6], 10, 64)
		m := mask.As4()
		ones := bits.OnesCount32(binary.BigEndian.Uint32(m[:]))
		out = append(out, route{dest: netip.PrefixFrom(dest, ones).Masked(), gateway: gw, iface: f[0], metric: metric,
			flags: linuxRouteFlagNames(uint32(flags))})
	}
	return out, nil
}

// parseProcIPv6Route reads /proc/net/ipv6_route: a route a line, no
// header: destination (32 hex digits, in network order), its prefix length
// (hex), source and its length, next hop, metric, refcnt, use, flags (hex),
// interface.
func parseProcIPv6Route(text string) ([]route, error) {
	var out []route
	for i, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		dest, err1 := hex.DecodeString(f[0])
		plen, err2 := strconv.ParseUint(f[1], 16, 8)
		hop, err3 := hex.DecodeString(f[4])
		if err1 != nil || err2 != nil || err3 != nil || len(dest) != 16 || len(hop) != 16 || plen > 128 {
			return nil, fmt.Errorf("ipv6_route line %d: %q", i+1, line)
		}
		metric, _ := strconv.ParseUint(f[5], 16, 32)
		flags, _ := strconv.ParseUint(f[8], 16, 32)
		out = append(out, route{dest: netip.PrefixFrom(netip.AddrFrom16([16]byte(dest)), int(plen)).Masked(),
			gateway: netip.AddrFrom16([16]byte(hop)), iface: f[9], metric: int64(metric), flags: linuxRouteFlagNames(uint32(flags))})
	}
	return out, nil
}

// MIB_IPFORWARD_ROW2 (GetIpForwardTable2's rows): the offsets of the fields
// a list reads. Its NET_LUID makes it 8-aligned on 32 and 64 bits alike, so
// a table's rows start at 8, after its count.
const (
	mibTable2Rows       = 8
	forwardRow2Size     = 104
	forwardRow2IfIndex  = 8
	forwardRow2Dest     = 12 // SOCKADDR_INET, then its prefix length at 40
	forwardRow2DestBits = 40
	forwardRow2NextHop  = 44
	forwardRow2Metric   = 84
	forwardRow2Protocol = 88
	forwardRow2Loopback = 92
)

// sockaddrInet reads a SOCKADDR_INET: its family, then an IPv4 address at 4
// (sockaddr_in) or an IPv6 one at 8 (sockaddr_in6).
func sockaddrInet(b []byte) (netip.Addr, bool) {
	switch binary.LittleEndian.Uint16(b) {
	case 2:
		return netip.AddrFrom4([4]byte(b[4:8])), true
	case 23:
		return netip.AddrFrom16([16]byte(b[8:24])), true
	}
	return netip.Addr{}, false
}

// windowsRouteProtocols name a route's NL_ROUTE_PROTOCOL (MIB_IPPROTO_*).
var windowsRouteProtocols = map[uint32]string{1: "other", 2: "local", 3: "static", 4: "icmp redirect", 8: "rip", 13: "ospf",
	14: "bgp", 19: "dhcp", 10002: "autostatic", 10006: "static", 10007: "static, no demand dial"}

// parseForwardTable2 reads a MIB_IPFORWARD_TABLE2: its count, then its rows
// from 8. names are the interfaces' names by index.
func parseForwardTable2(b []byte, names map[int]string) ([]route, error) {
	if len(b) < 4 {
		return nil, errShortTable
	}
	n := int(binary.LittleEndian.Uint32(b))
	if len(b) < mibTable2Rows+n*forwardRow2Size {
		return nil, errShortTable
	}
	out := make([]route, 0, n)
	for i := range n {
		r := b[mibTable2Rows+i*forwardRow2Size:][:forwardRow2Size]
		dest, ok := sockaddrInet(r[forwardRow2Dest:])
		if !ok {
			continue
		}
		hop, _ := sockaddrInet(r[forwardRow2NextHop:])
		idx := int(binary.LittleEndian.Uint32(r[forwardRow2IfIndex:]))
		iface := names[idx]
		if iface == "" {
			iface = "interface " + strconv.Itoa(idx)
		}
		proto := binary.LittleEndian.Uint32(r[forwardRow2Protocol:])
		flags := windowsRouteProtocols[proto]
		if flags == "" {
			flags = "protocol " + strconv.FormatUint(uint64(proto), 10)
		}
		if r[forwardRow2Loopback] != 0 {
			flags += ", loopback"
		}
		out = append(out, route{dest: netip.PrefixFrom(dest, int(r[forwardRow2DestBits])).Masked(), gateway: hop, iface: iface,
			metric: int64(binary.LittleEndian.Uint32(r[forwardRow2Metric:])), flags: flags})
	}
	return out, nil
}
