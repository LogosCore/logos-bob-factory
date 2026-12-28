package main

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/logoscore/logos-golang-factory-core/pkg/factory"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

var (
	netShareEnumErrRe = regexp.MustCompile(`(?i)^NetShareEnum\s+\\+([^:\s]+):\s*(?:.*?\()?error\s+(\d+)\)?$`)
	goPathPrefixRe    = regexp.MustCompile(`^(?:open|stat|lstat|remove|mkdir|rename|readdir|readdirnames|CreateFile|FindFirstFile|GetFileAttributesEx)\s+.+?:\s+(.+)$`)
)

func postprocessFileCommand(_ context.Context, call factory.PostprocessCall) (factory.PostprocessResult, error) {
	if call.Result.OK {
		return factory.PostprocessPass(call.Result), nil
	}
	msg := humanizeFileError(call.Args, call.Result.Err)
	res := factory.PostprocessFail(msg)
	if call.Result.Exit != nil {
		res = res.WithExit(*call.Result.Exit)
	}
	return res, nil
}

func humanizeFileError(args map[string]any, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "file operation failed"
	}

	targetPath, _ := protocol.ArgString(args, "path")
	credID, _ := protocol.ArgString(args, protocol.ParamCredential)
	hasCred := strings.TrimSpace(credID) != ""
	uncHost, uncShare, isUNC := splitTargetUNC(targetPath)

	// 1. Raw Win32 NetShareEnum numeric errors (from ambient Windows share discovery).
	if m := netShareEnumErrRe.FindStringSubmatch(trimmed); m != nil {
		host := m[1]
		if uncHost != "" {
			host = uncHost
		}
		code, _ := strconv.Atoi(m[2])
		return formatWin32ShareError(`\\`+host, code, hasCred)
	}

	low := strings.ToLower(trimmed)

	// 2. TCP / DNS transport failures when dialing SMB port 445.
	if isUNC || strings.Contains(low, ":445") {
		hostLabel := targetDisplay(targetPath, uncHost)
		switch {
		case strings.Contains(low, "no such host"):
			h := uncHost
			if h == "" {
				h = hostLabel
			}
			return fmt.Sprintf("Could not resolve host %q.", h)
		case strings.Contains(low, "connection refused"):
			return fmt.Sprintf("Cannot connect to %s on SMB port 445 (connection refused).", hostOrPath(uncHost, hostLabel))
		case strings.Contains(low, "i/o timeout"), strings.Contains(low, "deadline exceeded"), strings.Contains(low, "timed out"):
			return fmt.Sprintf("Timed out connecting to %s on SMB port 445 (host unreachable or blocked by firewall).", hostOrPath(uncHost, hostLabel))
		case strings.Contains(low, "no route to host"), strings.Contains(low, "network is unreachable"), strings.Contains(low, "host is down"):
			return fmt.Sprintf("Cannot reach %s (network or host unreachable).", hostOrPath(uncHost, hostLabel))
		case strings.Contains(low, "connection reset"), strings.Contains(low, "eof"):
			return fmt.Sprintf("SMB connection to %s was closed unexpectedly by the remote server.", hostOrPath(uncHost, hostLabel))
		}
	}

	// 3. SMB2 / NTSTATUS & Windows authentication and share errors.
	switch {
	case strings.Contains(low, "krb_ap_err_tkt_expired"), strings.Contains(low, "ticket expired"):
		return fmt.Sprintf("Kerberos authentication failed for %s: the ticket has expired.", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "kdc_err_s_principal_unknown"), strings.Contains(low, "server not found in kerberos database"):
		return fmt.Sprintf("Kerberos authentication failed for %s: SPN cifs/%s was not found in the KDC (try using the server's FQDN instead of its IP).", hostOrPath(uncHost, targetDisplay(targetPath, "")), uncHost)

	case strings.Contains(low, "krb_ap_err_skew"), strings.Contains(low, "clock skew"):
		return fmt.Sprintf("Kerberos authentication failed for %s: clock skew between this host and the KDC is too great.", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "could not find kdc"), strings.Contains(low, "error getting kdc"), strings.Contains(low, "no kdc"):
		return fmt.Sprintf("Kerberos authentication failed for %s: could not locate a KDC via DNS SRV for the ticket's realm.", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "status_logon_failure"), strings.Contains(low, "logon failure"),
		strings.Contains(low, "the specified network password is not correct"):
		return fmt.Sprintf("Authentication failed for %s: invalid username, password, or NTLM hash.", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "status_account_locked_out"), strings.Contains(low, "referenced account is currently locked out"):
		return fmt.Sprintf("Authentication failed for %s: the account is locked out.", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "status_account_disabled"), strings.Contains(low, "account is currently disabled"):
		return fmt.Sprintf("Authentication failed for %s: the account is disabled.", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "status_password_expired"), strings.Contains(low, "status_password_must_change"),
		strings.Contains(low, "password has expired"):
		return fmt.Sprintf("Authentication failed for %s: the account's password has expired.", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "status_account_restriction"):
		return fmt.Sprintf("Authentication failed for %s: account restrictions prevented sign-in (for example, blank password or workstation policy).", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "multiple connections to a server or shared resource by the same user"):
		return fmt.Sprintf("Windows already has an open SMB connection to %s under a different account; pass an explicit credential to open an isolated SMB2 session.", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "status_bad_network_name"), strings.Contains(low, "the network name cannot be found"):
		if uncHost != "" && uncShare != "" {
			return fmt.Sprintf(`Network share "\\%s\%s" was not found on \\%s.`, uncHost, uncShare, uncHost)
		}
		return fmt.Sprintf("Network share not found: %s.", targetDisplay(targetPath, uncHost))

	case strings.Contains(low, "the network path was not found"), strings.Contains(low, "status_bad_network_path"):
		return fmt.Sprintf("Cannot reach %s on SMB port 445 (network path not found or blocked by firewall).", hostOrPath(uncHost, targetDisplay(targetPath, "")))

	case strings.Contains(low, "status_access_denied"), strings.Contains(low, "access is denied"),
		strings.Contains(low, "access denied"), strings.Contains(low, "permission denied"):
		disp := targetDisplay(targetPath, uncHost)
		if isUNC {
			if !hasCred {
				return fmt.Sprintf("Access denied to %s using the session's identity (pass a credential to authenticate with another account).", disp)
			}
			return fmt.Sprintf("Access denied to %s (the selected credential does not have permission).", disp)
		}
		if disp != "" {
			return fmt.Sprintf("Permission denied: %s.", disp)
		}
		return "Permission denied."

	case strings.Contains(low, "status_object_name_not_found"), strings.Contains(low, "status_object_path_not_found"),
		strings.Contains(low, "no such file or directory"), strings.Contains(low, "file does not exist"),
		strings.Contains(low, "the system cannot find the file specified"),
		strings.Contains(low, "the system cannot find the path specified"):
		if disp := targetDisplay(targetPath, uncHost); disp != "" {
			return fmt.Sprintf("Path not found: %s.", disp)
		}
		return "Path not found."

	case strings.Contains(low, "status_object_name_collision"), strings.Contains(low, "file already exists"):
		if disp := targetDisplay(targetPath, uncHost); disp != "" {
			return fmt.Sprintf("%s already exists.", disp)
		}
		return "Destination path already exists."

	case strings.Contains(low, "status_sharing_violation"),
		strings.Contains(low, "the process cannot access the file because it is being used by another process"):
		if disp := targetDisplay(targetPath, uncHost); disp != "" {
			return fmt.Sprintf("Cannot access %s: the file is currently in use by another process.", disp)
		}
		return "The file is currently in use by another process."

	case strings.Contains(low, "status_directory_not_empty"), strings.Contains(low, "directory not empty"),
		strings.Contains(low, "the directory is not empty"):
		if disp := targetDisplay(targetPath, uncHost); disp != "" {
			return fmt.Sprintf("Directory %s is not empty (enable recursive delete to remove its contents).", disp)
		}
		return "Directory is not empty (enable recursive delete to remove its contents)."

	case strings.Contains(low, "status_disk_full"), strings.Contains(low, "no space left on device"),
		strings.Contains(low, "not enough space on the disk"):
		return "Not enough free disk space at destination."
	}

	// 4. Clean up generic go-smb2 "response error: ..." or Go os.PathError prefixes.
	cleaned := strings.TrimPrefix(trimmed, "response error: ")
	if m := goPathPrefixRe.FindStringSubmatch(cleaned); m != nil {
		reason := strings.TrimRight(strings.TrimSpace(m[1]), ".")
		if disp := targetDisplay(targetPath, uncHost); disp != "" {
			return fmt.Sprintf("%s: %s.", disp, reason)
		}
		return reason + "."
	}

	return cleaned
}

func formatWin32ShareError(server string, code int, hasCred bool) string {
	switch code {
	case 5: // ERROR_ACCESS_DENIED
		if !hasCred {
			return fmt.Sprintf("Access denied to %s using the session's Windows identity (pass a credential to authenticate with another account).", server)
		}
		return fmt.Sprintf("Access denied to %s (the selected credential does not have permission).", server)
	case 53: // ERROR_BAD_NETPATH
		return fmt.Sprintf("Cannot reach %s on SMB port 445 (network path not found or blocked by firewall).", server)
	case 64: // ERROR_NETNAME_DELETED
		return fmt.Sprintf("SMB connection to %s was closed by the remote server.", server)
	case 67: // ERROR_BAD_NET_NAME
		return fmt.Sprintf("Network share not found on %s.", server)
	case 86, 1326: // ERROR_INVALID_PASSWORD, ERROR_LOGON_FAILURE
		return fmt.Sprintf("Authentication failed for %s: invalid username or password.", server)
	case 1219: // ERROR_SESSION_CREDENTIAL_CONFLICT
		return fmt.Sprintf("Windows already has an open SMB connection to %s under a different account; pass an explicit credential to open an isolated SMB2 session.", server)
	case 1231, 1232: // ERROR_NETWORK_UNREACHABLE, ERROR_HOST_UNREACHABLE
		return fmt.Sprintf("Cannot reach %s (network or host unreachable).", server)
	case 1331: // ERROR_ACCOUNT_DISABLED
		return fmt.Sprintf("Authentication failed for %s: the account is disabled.", server)
	case 1907, 1330: // ERROR_PASSWORD_MUST_CHANGE, ERROR_PASSWORD_EXPIRED
		return fmt.Sprintf("Authentication failed for %s: the account's password has expired.", server)
	case 1909: // ERROR_ACCOUNT_LOCKED_OUT
		return fmt.Sprintf("Authentication failed for %s: the account is locked out.", server)
	case 2114: // NERR_ServerNotStarted
		return fmt.Sprintf("The SMB server service is not running on %s.", server)
	default:
		return fmt.Sprintf("Could not list shares on %s (Windows SMB error %d).", server, code)
	}
}

func splitTargetUNC(raw string) (host, share string, ok bool) {
	p := strings.TrimSpace(raw)
	if !strings.HasPrefix(p, `\\`) {
		return "", "", false
	}
	rest := strings.ReplaceAll(p[2:], "/", `\`)
	var parts []string
	for _, seg := range strings.Split(rest, `\`) {
		if seg != "" {
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 || parts[0] == "." || parts[0] == ".." || parts[0] == "?" {
		return "", "", false
	}
	if len(parts) >= 2 {
		return parts[0], parts[1], true
	}
	return parts[0], "", true
}

func targetDisplay(targetPath, uncHost string) string {
	p := strings.TrimSpace(targetPath)
	if p != "" {
		return p
	}
	if uncHost != "" {
		return `\\` + uncHost
	}
	return ""
}

func hostOrPath(uncHost, fallback string) string {
	if uncHost != "" {
		return `\\` + uncHost
	}
	if fallback != "" {
		return fallback
	}
	return "remote SMB server"
}
