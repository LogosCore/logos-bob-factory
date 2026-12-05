//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// hostSockets reads the sockets of the minion's network namespace from
// /proc/net, and who holds each from the processes' file descriptors
// (/proc/<pid>/fd: socket:[inode]); a process the minion may not read (of
// another user, the minion not root) leaves its sockets' process unknown.
func hostSockets() ([]sock, error) {
	var all []procNetSocket
	read := 0
	for _, proto := range []string{"tcp", "tcp6", "udp", "udp6"} {
		b, err := os.ReadFile("/proc/net/" + proto)
		if err != nil {
			continue // IPv6 off, say
		}
		read++
		socks, err := parseProcNet(proto, string(b))
		if err != nil {
			return nil, err
		}
		all = append(all, socks...)
	}
	if read == 0 {
		return nil, os.ErrNotExist
	}
	owners := socketOwners()
	out := make([]sock, len(all))
	for i, s := range all {
		s.pid = owners[s.inode]
		out[i] = s.sock
	}
	return out, nil
}

// socketOwners are the pids holding each socket, by inode: the first pid
// found for one more than one process holds.
func socketOwners() map[string]int {
	out := map[string]int{}
	dirs, err := filepath.Glob("/proc/[0-9]*/fd")
	if err != nil {
		return out
	}
	for _, dir := range dirs {
		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(dir)))
		if err != nil {
			continue
		}
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err != nil || !strings.HasPrefix(target, "socket:[") {
				continue
			}
			inode := strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")
			if _, seen := out[inode]; !seen {
				out[inode] = pid
			}
		}
	}
	return out
}
