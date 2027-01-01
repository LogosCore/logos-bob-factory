package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/logoscore/logos-golang-factory-core/pkg/factory"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

func postprocessIfaces(ctx context.Context, call factory.PostprocessCall) (factory.PostprocessResult, error) {
	return postprocessMachineTable(ctx, call, func(tbl protocol.Table) (factory.MachineEnrichment, bool) {
		ifaces := extractTableInterfaces(tbl)
		if len(ifaces) == 0 {
			return factory.MachineEnrichment{}, false
		}
		return factory.MachineEnrichment{Interfaces: ifaces}, true
	})
}

func postprocessRoutes(ctx context.Context, call factory.PostprocessCall) (factory.PostprocessResult, error) {
	return postprocessMachineTable(ctx, call, func(tbl protocol.Table) (factory.MachineEnrichment, bool) {
		routes := extractTableRoutes(tbl)
		if len(routes) == 0 {
			return factory.MachineEnrichment{}, false
		}
		return factory.MachineEnrichment{Routes: routes}, true
	})
}

func postprocessLogons(ctx context.Context, call factory.PostprocessCall) (factory.PostprocessResult, error) {
	return postprocessMachineTable(ctx, call, func(tbl protocol.Table) (factory.MachineEnrichment, bool) {
		logins := extractTableLogons(tbl)
		if len(logins) == 0 {
			return factory.MachineEnrichment{}, false
		}
		return factory.MachineEnrichment{Logins: logins}, true
	})
}

func preprocessShell(_ context.Context, call factory.PreprocessCall) (factory.PreprocessResult, error) {
	args := make(map[string]any, 2)
	for _, key := range []string{"command", "timeout"} {
		if value, ok := call.Args[key]; ok {
			args[key] = value
		}
	}
	return factory.PreprocessResult{Args: args}, nil
}

func postprocessShell(ctx context.Context, call factory.PostprocessCall) (factory.PostprocessResult, error) {
	pass := factory.PostprocessPass(call.Result)
	if !machineEnrichmentRequested(call) {
		return pass, nil
	}
	raw, err := call.Out(ctx)
	if err != nil {
		slog.Warn("machine enrichment: read task output", "command", call.Command, "task_id", call.TaskID, "err", err)
		return pass, nil
	}
	enrichMachineOutput(ctx, call, normalizeScriptOut(raw), false)
	return pass, nil
}

func machineEnrichmentRequested(call factory.PostprocessCall) bool {
	enabled, _ := protocol.ArgBool(call.Args, "enrich_machine")
	return call.Result.OK && enabled && call.HasScope(protocol.ScopeMachinesWrite)
}

func enrichMachineOutput(ctx context.Context, call factory.PostprocessCall, out []byte, structured bool) {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return
	}
	enrichment := factory.MachineEnrichment{RawText: string(out)}
	if structured && trimmed[0] == '{' && json.Valid(trimmed) {
		var payload struct {
			MachineEnrichment json.RawMessage `json:"machine_enrichment"`
		}
		if err := json.Unmarshal(trimmed, &payload); err == nil && len(payload.MachineEnrichment) > 0 {
			parsed := enrichment
			if err := json.Unmarshal(payload.MachineEnrichment, &parsed); err != nil {
				slog.Warn("machine enrichment: decode script JSON", "command", call.Command, "task_id", call.TaskID, "err", err)
			} else {
				enrichment = parsed
			}
		}
	}
	if _, err := call.EnrichSessionMachine(ctx, enrichment); err != nil {
		slog.Warn("machine enrichment: update session machine", "command", call.Command, "task_id", call.TaskID, "session_id", call.SessionID, "err", err)
	}
}

func postprocessMachineTable(
	ctx context.Context,
	call factory.PostprocessCall,
	extract func(protocol.Table) (factory.MachineEnrichment, bool),
) (factory.PostprocessResult, error) {
	pass := factory.PostprocessPass(call.Result)
	if !call.Result.OK || !call.HasScope(protocol.ScopeMachinesWrite) {
		return pass, nil
	}
	raw, err := call.Data(ctx)
	if err != nil {
		slog.Warn("machine enrichment: read task data", "command", call.Command, "task_id", call.TaskID, "err", err)
		return pass, nil
	}
	if len(raw) == 0 {
		return pass, nil
	}
	var tbl protocol.Table
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&tbl); err != nil {
		slog.Warn("machine enrichment: decode table data", "command", call.Command, "task_id", call.TaskID, "err", err)
		return pass, nil
	}
	enrichment, ok := extract(tbl)
	if !ok {
		return pass, nil
	}
	if _, err := call.EnrichSessionMachine(ctx, enrichment); err != nil {
		slog.Warn("machine enrichment: update session machine", "command", call.Command, "task_id", call.TaskID, "session_id", call.SessionID, "err", err)
	}
	return pass, nil
}

func tableColumnMap(cols []protocol.TableColumn) map[string]int {
	m := make(map[string]int, len(cols))
	for i, c := range cols {
		m[c.Key] = i
	}
	return m
}

func cellString(row []any, idx int, ok bool) string {
	if !ok || idx < 0 || idx >= len(row) || row[idx] == nil {
		return ""
	}
	s, _ := row[idx].(string)
	return strings.TrimSpace(s)
}

func cellInt64(row []any, idx int, ok bool) int64 {
	if !ok || idx < 0 || idx >= len(row) || row[idx] == nil {
		return 0
	}
	switch v := row[idx].(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if f, err := v.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

func extractTableInterfaces(tbl protocol.Table) []factory.MachineInterface {
	cols := tableColumnMap(tbl.Columns)
	nameIdx, hasName := cols["name"]
	macIdx, hasMAC := cols["mac"]
	addrIdx, hasAddr := cols["addresses"]
	if !hasAddr {
		return nil
	}
	var out []factory.MachineInterface
	for _, row := range tbl.Rows {
		rawAddrs := cellString(row, addrIdx, hasAddr)
		if rawAddrs == "" {
			continue
		}
		var addrs []string
		for _, part := range strings.Split(rawAddrs, ",") {
			cidr := strings.TrimSpace(part)
			if cidr == "" || isLocalNoiseCIDR(cidr) {
				continue
			}
			addrs = append(addrs, cidr)
		}
		if len(addrs) == 0 {
			continue
		}
		out = append(out, factory.MachineInterface{
			Name:      cellString(row, nameIdx, hasName),
			MAC:       cellString(row, macIdx, hasMAC),
			Addresses: addrs,
		})
	}
	return out
}

func extractTableRoutes(tbl protocol.Table) []factory.MachineRoute {
	cols := tableColumnMap(tbl.Columns)
	destIdx, hasDest := cols["destination"]
	gwIdx, hasGW := cols["gateway"]
	ifIdx, hasIf := cols["interface"]
	if !hasDest || !hasGW {
		return nil
	}
	var out []factory.MachineRoute
	for _, row := range tbl.Rows {
		dest := cellString(row, destIdx, hasDest)
		gw := cellString(row, gwIdx, hasGW)
		if dest == "" || gw == "" {
			continue
		}
		out = append(out, factory.MachineRoute{
			Destination: dest,
			Gateway:     gw,
			Interface:   cellString(row, ifIdx, hasIf),
		})
	}
	return out
}

func extractTableLogons(tbl protocol.Table) []factory.MachineLogin {
	cols := tableColumnMap(tbl.Columns)
	userIdx, hasUser := cols["user"]
	sessIdx, hasSess := cols["session"]
	fromIdx, hasFrom := cols["from"]
	startedIdx, hasStarted := cols["started"]
	if !hasUser {
		return nil
	}
	type loginKey struct {
		user string
		from string
	}
	type acc struct {
		login   factory.MachineLogin
		started int64
	}
	var order []loginKey
	byKey := map[loginKey]*acc{}
	for _, row := range tbl.Rows {
		user := cellString(row, userIdx, hasUser)
		if user == "" || strings.HasSuffix(user, "$") {
			continue
		}
		from := unpackLogonFrom(cellString(row, fromIdx, hasFrom))
		tty := unpackLogonSession(cellString(row, sessIdx, hasSess))
		started := cellInt64(row, startedIdx, hasStarted)
		lastSeen := ""
		if started > 0 {
			lastSeen = time.Unix(started, 0).UTC().Format("2006-01-02 15:04 UTC")
		}
		k := loginKey{user: strings.ToLower(user), from: strings.ToLower(from)}
		if existing, exists := byKey[k]; exists {
			existing.login.Count++
			if started >= existing.started {
				existing.started = started
				if lastSeen != "" {
					existing.login.LastSeen = lastSeen
				}
				if tty != "" {
					existing.login.TTY = tty
				}
			} else if existing.login.TTY == "" && tty != "" {
				existing.login.TTY = tty
			}
			continue
		}
		order = append(order, k)
		byKey[k] = &acc{
			login: factory.MachineLogin{
				User:     user,
				From:     from,
				TTY:      tty,
				LastSeen: lastSeen,
				Count:    1,
			},
			started: started,
		}
	}
	out := make([]factory.MachineLogin, 0, len(order))
	for _, k := range order {
		out = append(out, byKey[k].login)
	}
	return out
}

// unpackLogonFrom extracts a clean topology-linkable IP or hostname from BOB's
// logons "from" cell: Windows WTS formats "CLIENT (10.10.5.4)", and Linux
// logind formats "remote_user@10.0.1.50" when REMOTE_USER is present.
func unpackLogonFrom(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if open := strings.LastIndex(s, " ("); open >= 0 && strings.HasSuffix(s, ")") {
		inside := strings.TrimSpace(s[open+2 : len(s)-1])
		if _, err := netip.ParseAddr(inside); err == nil {
			return inside
		}
	}
	if at := strings.LastIndexByte(s, '@'); at >= 0 && at+1 < len(s) {
		return strings.TrimSpace(s[at+1:])
	}
	return s
}

// unpackLogonSession extracts the terminal or Windows station name from BOB's
// logons "session" cell ("3 (pts/0)" -> "pts/0", "2 (RDP-Tcp#0)" -> "RDP-Tcp#0").
func unpackLogonSession(s string) string {
	s = strings.TrimSpace(s)
	if open := strings.LastIndex(s, " ("); open >= 0 && strings.HasSuffix(s, ")") {
		if inside := strings.TrimSpace(s[open+2 : len(s)-1]); inside != "" {
			return inside
		}
	}
	return s
}

func isLocalNoiseCIDR(cidr string) bool {
	if slash := strings.LastIndexByte(cidr, '/'); slash >= 0 {
		host := cidr[:slash]
		if pct := strings.IndexByte(host, '%'); pct >= 0 {
			host = host[:pct]
		}
		if a, err := netip.ParseAddr(host); err == nil {
			a = a.Unmap()
			return a.IsLoopback() || a.IsUnspecified() || a.IsMulticast() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast()
		}
	}
	return false
}
