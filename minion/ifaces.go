package main

import (
	"net"
	"strings"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// ifaces lists the host's network interfaces, in the host's order: each one's
// name, index, hardware address, addresses (with their prefix lengths), MTU
// and flags (up, loopback, ...), as Go's net package reads them on every OS.
func (r *runner) ifaces(t *task) {
	list, err := net.Interfaces()
	if err != nil {
		r.end(t, false, nil, "interfaces: "+err.Error())
		return
	}
	rows := make([][]any, 0, len(list))
	for _, ifc := range list {
		var addrs []string
		if as, err := ifc.Addrs(); err == nil {
			for _, a := range as {
				addrs = append(addrs, a.String())
			}
		}
		rows = append(rows, ifaceRow(ifc, addrs))
	}
	r.sendTable(t, "Network interfaces", ifaceColumns, rows)
}

var ifaceColumns = []protocol.TableColumn{
	textCol("name", "Name"), intCol("index", "Index"), textCol("mac", "MAC"), textCol("addresses", "Addresses"),
	intCol("mtu", "MTU"), textCol("flags", "Flags"),
}

// ifaceRow is an interface as a row: an empty cell where it has none (a
// loopback's MAC, an interface's addresses).
func ifaceRow(ifc net.Interface, addrs []string) []any {
	return []any{ifc.Name, int64(ifc.Index), orNil(ifc.HardwareAddr.String()), orNil(strings.Join(addrs, ", ")), orNil(int64(ifc.MTU)),
		orNil(strings.ReplaceAll(ifc.Flags.String(), "|", ", "))}
}

// ifaceNames are the host's interfaces' names by index.
func ifaceNames() map[int]string {
	out := map[int]string{}
	if list, err := net.Interfaces(); err == nil {
		for _, i := range list {
			out[i.Index] = i.Name
		}
	}
	return out
}
