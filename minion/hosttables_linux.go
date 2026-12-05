//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// hostRoutes reads /proc/net/route and /proc/net/ipv6_route (the latter
// absent where IPv6 is off).
func hostRoutes() ([]route, error) {
	b, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil, err
	}
	out, err := parseProcRoute(string(b))
	if err != nil {
		return nil, err
	}
	if b, err := os.ReadFile("/proc/net/ipv6_route"); err == nil {
		v6, err := parseProcIPv6Route(string(b))
		if err != nil {
			return nil, err
		}
		out = append(out, v6...)
	}
	return out, nil
}

// hostNeighbors dumps the kernel's neighbour table over netlink.
func hostNeighbors() ([]neighbor, error) {
	b, err := syscall.NetlinkRIB(syscall.RTM_GETNEIGH, syscall.AF_UNSPEC)
	if err != nil {
		return nil, err
	}
	return parseNeighDump(b)
}

// logindSessions is where logind keeps a file for each session.
const logindSessions = "/run/systemd/sessions"

// hostLogons reads logind's sessions where it keeps them, else utmp.
func hostLogons() ([]logon, error) {
	if entries, err := os.ReadDir(logindSessions); err == nil {
		var out []logon
		for _, e := range entries {
			if strings.Contains(e.Name(), ".") || e.IsDir() {
				continue // its FIFOs: <id>.ref
			}
			b, err := os.ReadFile(filepath.Join(logindSessions, e.Name()))
			if err != nil {
				continue
			}
			if l, ok := parseLogindSession(e.Name(), string(b)); ok {
				out = append(out, l)
			}
		}
		return out, nil
	}
	for _, path := range []string{"/run/utmp", "/var/run/utmp"} {
		if b, err := os.ReadFile(path); err == nil {
			return parseUtmp(b, hostUtmpLayout()), nil
		}
	}
	return nil, errors.New("neither logind's sessions (" + logindSessions + ") nor utmp (/run/utmp) on this host")
}

// hostUtmpLayout is glibc's struct utmp on the minion's architecture.
func hostUtmpLayout() utmpLayout {
	switch runtime.GOARCH {
	case "386", "amd64", "arm":
		return utmp384
	}
	return utmp400
}

// rpmQueryFormat is what parseRpmQuery reads: a package a line, its fields
// tab-separated.
const rpmQueryFormat = `%{NAME}\t%|EPOCH?{%{EPOCH}:}|%{VERSION}-%{RELEASE}\t%{ARCH}\t%{VENDOR}\t%{INSTALLTIME}\t%{SIZE}\n`

// rpmWait is how long software waits for rpm to list its packages.
const rpmWait = 2 * time.Minute

// hostSoftware reads every package database it finds: dpkg's (with the day
// each package's file list was written, as it was installed or last
// upgraded), apk's, pacman's, and rpm's through the rpm command.
func hostSoftware(ctx context.Context) ([]pkg, error) {
	var out []pkg
	found := false
	if b, err := os.ReadFile("/var/lib/dpkg/status"); err == nil {
		found = true
		for _, p := range parseDpkgStatus(string(b)) {
			for _, name := range []string{p.name + ":" + p.arch, p.name} {
				if fi, err := os.Stat("/var/lib/dpkg/info/" + name + ".list"); err == nil {
					p.installed = day(fi.ModTime().Unix())
					break
				}
			}
			out = append(out, p)
		}
	}
	if b, err := os.ReadFile("/lib/apk/db/installed"); err == nil {
		found = true
		out = append(out, parseApkInstalled(string(b))...)
	}
	if dirs, err := os.ReadDir("/var/lib/pacman/local"); err == nil {
		found = true
		for _, d := range dirs {
			if b, err := os.ReadFile(filepath.Join("/var/lib/pacman/local", d.Name(), "desc")); err == nil {
				if p, ok := parsePacmanDesc(string(b)); ok {
					out = append(out, p)
				}
			}
		}
	}
	if rpm, err := exec.LookPath("rpm"); err == nil && rpmDatabase() {
		found = true
		ctx, cancel := context.WithTimeout(ctx, rpmWait)
		defer cancel()
		var stdout, stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, rpm, "-qa", "--queryformat", rpmQueryFormat)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return nil, errors.New("rpm -qa: " + strings.TrimSpace(err.Error()+": "+stderr.String()))
		}
		out = append(out, parseRpmQuery(stdout.String())...)
	}
	if !found {
		return nil, errors.New("no package database this minion reads (dpkg, apk, pacman, rpm)")
	}
	return out, nil
}

// rpmDatabase reports whether the host keeps an rpm database: a host with
// the rpm command and none (a Debian with rpm installed) has no packages
// of rpm's.
func rpmDatabase() bool {
	for _, dir := range []string{"/var/lib/rpm", "/usr/lib/sysimage/rpm"} {
		if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
			return true
		}
	}
	return false
}
