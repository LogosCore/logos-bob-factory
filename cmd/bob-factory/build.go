package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"

	"github.com/logoscore/logos-golang-factory-core/pkg/factory"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

// buildSchema is what BOB builds: dummy minions, which print their config
// when run with describe. It declares one field of each kind a build schema
// adds (datetime, enum_list, file), HTTP connection parameters, and commands
// of each kind (required, picked by default, picked by the operator), so the
// build flow can be worked out end to end before a real factory exists.
// Version 2: the JSON-only targets dummy and dummy-lite are gone. Version 3:
// connection parameters by kind. The TCP channel (bind-persistent) came
// later: a channel added needs no new version. Version 4: the minions read a
// minion config (MinionConfig), its channels, fields and connection
// parameters numbered (minion/fields.go), so no instance of version 3 is
// offered a build that carries one. Version 5: each build's own exit codes
// (ErrorCodesPerBuild), which an instance of version 4 would not build in.
// Version 6: Linux on ARM (linux/arm64, and linux/arm with its goarm field,
// for that platform alone), which an instance of version 5 does not
// compile.
var buildSchema = protocol.BuildSchema{
	SchemaVersion: protocol.BuildSchemaV3,
	Version:       6,
	// Core's minion config, the build's settings numbered: BOB's choice is
	// to bake it in whole (minion.cfg), and its minions read it by number.
	MinionConfig: true,
	Channels: []protocol.BuildChannel{{
		// Version 4 adds the mode: BOB builds a url-based connection, the
		// default, as a version 3 one, and refuses a factory-based one
		// (factoryBased): its minions take their addresses from the base
		// URL, and BOB decides none.
		ModuleName: "http", Num: 1, Versions: []int{3, 4},
		// Requests first (a build that names no kind polls), and a WebSocket
		// core pushes tasks over, whose handshake is always a GET.
		Kinds: []protocol.BuildKind{
			{Kind: protocol.KindReverseCall, Fields: []protocol.FieldSpec{
				{
					Key: "method", Num: 1, Type: protocol.FieldEnum, Label: "Method", Default: "POST", Group: "HTTP", Order: 1,
					Description: "The HTTP method the minion sends its messages with.",
					Options:     []protocol.EnumOption{{Value: "GET"}, {Value: "POST"}, {Value: "PUT"}},
				},
				pathPrefix("Every request path starts with it, e.g. /cdn/assets/ when the front forwards only that path."),
			}},
			{Kind: protocol.KindReversePersistent, Fields: []protocol.FieldSpec{
				pathPrefix("The WebSocket's path starts with it, e.g. /cdn/assets/ when the front forwards only that path."),
			}},
		},
	}, {
		// The TCP channel: a minion that listens, which core reaches by
		// asking the channel to dial it (bind-persistent), or one that
		// dials the channel and stays (reverse-persistent) or dials it for
		// each exchange (reverse-call). The ports and the rest are the
		// channel's own fields: BOB adds none.
		ModuleName: "tcp", Num: 2, Versions: []int{1},
		Kinds: []protocol.BuildKind{{Kind: protocol.KindBindPersistent}, {Kind: protocol.KindReversePersistent}, {Kind: protocol.KindReverseCall}},
	}},
	// Its minions encrypt with AES-256-CBC and HMAC-SHA256; core generates
	// each one's keys and BOB writes them into the artifact.
	Crypto: protocol.CryptoAES256CBCHMACSHA256,
	// Its minions claim a persisted session when built with one.
	PersistedSessions: true,
	// The minions move between their connections as the build's failover
	// settings say (minion/failover.go).
	Failover: true,
	// The minions run up to the build's number of tasks at once, which core
	// changes live (minion/tasks.go, max_tasks).
	MaxTasks: true,
	// The minions inflate packed items, and pack their own where it pays
	// when the build has compression on (minion/packing.go).
	Compression: []string{protocol.CompressionDeflate},
	// Connection problems are ignored by default on new sessions so transient
	// drops and failed check-ins stay recorded without flagging unread badges.
	DefaultFeedbackIgnores: []string{"connection_error"},
	Fields: []protocol.FieldSpec{
		{
			Key: "greeting", Num: 1, Type: protocol.FieldString, Label: "Greeting", Default: "hello from BOB", MaxLength: 200,
			Order: 1, Description: "What the dummy minion says.",
		},
		{
			Key: "kill_date", Num: 2, Type: protocol.FieldDatetime, Label: "Kill date", Group: "Limits", Order: 2,
			Description: "When the minion stops for good.",
		},
		{
			Key: "punches", Num: 3, Type: protocol.FieldEnumList, Label: "Punches it takes", Order: 3,
			Options: []protocol.EnumOption{{Value: "jab"}, {Value: "cross"}, {Value: "hook"}, {Value: "uppercut"}},
		},
		{
			Key: "badge", Num: 4, Type: protocol.FieldFile, Label: "Badge", Order: 4, Accept: []string{"image/*"}, MaxSize: 256 << 10,
			Description: "An image the minion would wear. BOB checks it as it builds; a file's bytes never go in a minion config.",
		},
	},
	Metadata: []protocol.FieldSpec{
		{
			Key: "go_version", Type: protocol.FieldString, Label: "Go version", Group: "Build", Order: 1, Required: true,
			Description: "The Go toolchain version that compiled the binary.",
		},
		{
			Key: "config_size", Type: protocol.FieldBytes, Label: "Minion config size", Group: "Build", Order: 2, Required: true,
			Description: "Size of the numbered CBOR minion config baked into the binary.",
		},
		{
			Key: "command_count", Type: protocol.FieldInt, Label: "Compiled commands", Group: "Build", Order: 3, Required: true,
			Description: "How many commands were built into this minion.",
		},
		{
			Key: "invocation", Type: protocol.FieldString, Format: protocol.FormatMultiline, Label: "Describe command", Group: "Usage", Order: 4, Required: true,
			Description: "Run with describe to inspect the config baked into the binary.",
		},
		{
			Key: "badge_sha256", Type: protocol.FieldString, Label: "Badge SHA-256", Group: "Build", Order: 5,
			Description: "SHA-256 of the verified badge image, when one was supplied.",
		},
		{
			Key: "build_token", Type: protocol.FieldSecret, Label: "Build token", Group: "Verification", Order: 6, Required: true,
			Description: "Per-build verification secret (never logged or indexed in build search).",
		},
	},
	Targets: []protocol.BuildTarget{
		{
			ID: "linux-elf", Label: "Linux binary", Format: protocol.FormatELF,
			Platforms:      []string{"linux/amd64", "linux/386", "linux/arm64", "linux/arm"},
			Traits:         []string{protocol.TraitStatic, protocol.TraitConsole},
			OptionalTraits: []string{"badged"},
			Description:    "A static Linux binary, the dummy minion: run with describe, it prints the config baked in when it was compiled.",
			// 32-bit ARM comes in versions: the build says which (GOARM).
			Fields: []protocol.FieldSpec{{
				Key: "goarm", Num: 5, Type: protocol.FieldEnum, Label: "ARM version", Default: "7", Group: "Platform", Order: 5,
				Platforms: []string{"linux/arm"},
				Description: "The oldest ARM the minion runs on (GOARM). 7 for most boards and phones since 2011; " +
					"6 for the first Raspberry Pis and the Pi Zero; 5 for older ARM, with no floating-point unit.",
				Options: []protocol.EnumOption{
					{Value: "7", Label: "ARMv7"},
					{Value: "6", Label: "ARMv6"},
					{Value: "5", Label: "ARMv5", Description: "Floating point in software: slower."},
				},
			}},
			Metadata: []protocol.FieldSpec{{
				Key: "goarm", Type: protocol.FieldString, Label: "ARM version (GOARM)", Group: "Platform", Order: 7,
				Platforms:   []string{"linux/arm"},
				Description: "Effective GOARM level compiled into the 32-bit ARM binary.",
			}},
			// Linux has no named pipes: its tunnels open the rest.
			Opens: []string{protocol.OpenTCP, protocol.OpenUDP, protocol.OpenUnix, protocol.OpenSource, protocol.OpenTLS, protocol.OpenProcess,
				protocol.OpenAccept, protocol.OpenICMP},
		},
		{
			ID: "windows-exe", Label: "Windows executable", Format: protocol.FormatEXE,
			Platforms:      []string{"windows/amd64", "windows/386", "windows/arm64"},
			Traits:         []string{protocol.TraitConsole},
			OptionalTraits: []string{"badged"},
			Description: "A Windows console program (.exe), the same dummy minion: its shell is cmd.exe, its machine id " +
				"the firmware's UUID or the install's MachineGuid, its hello says its integrity level and domain.",
		},
	},
	Commands: []protocol.BuildCommand{
		{
			ID: "sleep", Op: 1, Label: "Sleep", Required: true,
			Description: "Changes how long the minion waits between check-ins.",
			Params: []protocol.FieldSpec{
				{Key: "interval", Num: 1, Type: protocol.FieldDuration, Label: "Interval", Required: true},
				{
					Key: "jitter", Num: 2, Type: protocol.FieldInt, Label: "Jitter", Unit: "%", Min: 0, Max: 100, Default: 10,
					Description: "How far each wait may stray from the interval.",
				},
			},
		},
		{ID: "exit", Op: 2, Label: "Exit", Required: true, Description: "Stops the minion for good."},
		{ID: "hello", Op: 3, Label: "Say hello", Default: true, Description: "Answers with the build's greeting."},
		{
			ID: "ls", Op: 4, Label: "List a directory", Default: true, Postprocess: true,
			Result: protocol.ResultDirListing, Action: protocol.ActionListDir,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Path", Default: ".", Order: 1},
				smbCredentialParam(2, 2),
			},
		},
		{
			ID: "download", Op: 5, Label: "Download a file", Postprocess: true,
			Description: "Sends a file from the minion's host to core.",
			Result:      protocol.ResultFileDownload, Action: protocol.ActionDownloadFile,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Path", Required: true, Order: 1},
				{Key: protocol.ParamMaxRate, Num: 2, Type: protocol.FieldBytes, Label: "Max speed", Unit: "B/s", Min: 0, Default: 0, Order: 2,
					Description: "The most the file moves, bytes a second; 0 for no cap."},
				smbCredentialParam(3, 3),
			},
		},
		{
			ID: "stream_download", Op: 6, Label: "Stream a file",
			Description: "Streams a file of any size from the minion's host to whoever downloads it; core keeps none of it.",
			Result:      protocol.ResultFileStream, Action: protocol.ActionStreamFile,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Path", Required: true, Order: 1},
				{Key: protocol.ParamMaxRate, Num: 2, Type: protocol.FieldBytes, Label: "Max speed", Unit: "B/s", Min: 0, Default: 0, Order: 2,
					Description: "The most the file moves, bytes a second; 0 for no cap."},
				smbCredentialParam(3, 3),
			},
		},
		{
			ID: "upload", Op: 7, Label: "Upload a file", Postprocess: true,
			Description: "Puts a file from core on the minion's host.",
			Result:      protocol.ResultFileUpload, Action: protocol.ActionUploadFile,
			Params: []protocol.FieldSpec{
				{Key: "file", Num: 1, Type: protocol.FieldFile, Label: "File", Required: true, Order: 1},
				{Key: "path", Num: 2, Type: protocol.FieldString, Label: "Path", Required: true, Order: 2,
					Description: "Where it goes on the host; a folder takes it under its own name."},
				{Key: "overwrite", Num: 3, Type: protocol.FieldBool, Label: "Overwrite", Default: false, Order: 3,
					Description: "Replace a file already there."},
				{Key: protocol.ParamMaxRate, Num: 4, Type: protocol.FieldBytes, Label: "Max speed", Unit: "B/s", Min: 0, Default: 0, Order: 4,
					Description: "The most the file moves, bytes a second; 0 for no cap."},
				smbCredentialParam(5, 5),
			},
		},
		{
			ID: "stream_upload", Op: 8, Label: "Stream a file up", Postprocess: true,
			Description: "Puts a file of any size on the minion's host, streamed as it is uploaded; core keeps none of it.",
			Result:      protocol.ResultFileUpload, Action: protocol.ActionUploadStream,
			Params: []protocol.FieldSpec{
				{Key: "stream", Num: 1, Type: protocol.FieldStream, Label: "File", Order: 1,
					Description: "Picked in the browser, it goes once the task is queued. Left out, upload it with curl from the task's view."},
				{Key: "path", Num: 2, Type: protocol.FieldString, Label: "Path", Required: true, Order: 2,
					Description: "Where it goes on the host. A folder takes a picked file under its own name; with curl, name the file."},
				{Key: "overwrite", Num: 3, Type: protocol.FieldBool, Label: "Overwrite", Default: false, Order: 3,
					Description: "Replace a file already there."},
				{Key: protocol.ParamMaxRate, Num: 4, Type: protocol.FieldBytes, Label: "Max speed", Unit: "B/s", Min: 0, Default: 0, Order: 4,
					Description: "The most the file moves, bytes a second; 0 for no cap."},
				smbCredentialParam(5, 5),
			},
		},
		{
			ID: "rm", Op: 9, Label: "Delete a file or folder", Postprocess: true,
			Description: "Removes a file, a link (not what it points to) or a folder on the minion's host; never a filesystem's root.",
			Action:      protocol.ActionDeletePath,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Path", Required: true, Order: 1},
				{Key: "recursive", Num: 2, Type: protocol.FieldBool, Label: "With what is in it", Default: false, Order: 2,
					Description: "A folder that is not empty goes with everything in it."},
				smbCredentialParam(3, 3),
			},
		},
		{
			ID: "walk", Op: 10, Label: "Walk a directory",
			Description: "Lists a directory and the folders under it, breadth first, into core's file browser as it goes; links are not followed.",
			Action:      protocol.ActionWalkDir,
			Result:      protocol.ResultDirWalk,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Path", Required: true, Order: 1},
				{Key: "depth", Num: 2, Type: protocol.FieldInt, Label: "Depth", Default: 5, Order: 2,
					Description: "How many levels of folders under it to go down; 0 for all."},
				{Key: "max_folders", Num: 3, Type: protocol.FieldInt, Label: "At most", Default: 10000, Order: 3,
					Description: "Folders to list before it stops; 0 for no limit (stop it from its task)."},
				{Key: "hidden", Num: 4, Type: protocol.FieldBool, Label: "Into hidden folders", Default: true, Order: 4},
				{Key: "one_fs", Num: 5, Type: protocol.FieldBool, Label: "Stay on its file system", Default: true, Order: 5,
					Description: "Folders on another file system (a mount, /proc) are not entered."},
				smbCredentialParam(6, 6),
			},
		},
		{
			ID: "shell", Op: 11, Label: "Run a shell command",
			Description: "Runs a command in the system shell (sh on Linux, cmd.exe on Windows) and answers with its output.",
			Preprocess:  true, Postprocess: true, APIScopes: []string{protocol.ScopeMachinesWrite},
			Params: []protocol.FieldSpec{
				{Key: "command", Type: protocol.FieldString, Label: "Command", Required: true, Order: 1},
				{Key: "timeout", Type: protocol.FieldDuration, Label: "Timeout", Default: "30s", Order: 2},
				{Key: "enrich_machine", Type: protocol.FieldBool, Label: "Enrich session machine", Default: false, Order: 3,
					Description: "Parse supported recon output (ip a, ip ro, last, ipconfig /all, route print, quser, net session) into the session's Findings machine."},
			},
			WireParams: []protocol.FieldSpec{
				{Key: "command", Num: 1, Type: protocol.FieldString, Required: true},
				{Key: "timeout", Num: 2, Type: protocol.FieldDuration, Default: "30s"},
			},
		},
		{
			// The old id of switch_connection: kept for the builds that have
			// it, whose minions run op 12; new ones run op 22.
			ID: "switch", Op: 12, Label: "Switch connection", Legacy: true,
			Description: "Moves the minion to another of its connections, once that one answers; it stays on the one it has if not.",
			Action:      protocol.ActionSwitchConnection,
			Params: []protocol.FieldSpec{
				{Key: "conn", Num: 1, Type: protocol.FieldInt, Format: protocol.FormatConnection, Label: "Connection",
					Required: true, Min: 1, Order: 1, Description: "The connection to move to."},
				{Key: "for", Num: 2, Type: protocol.FieldDuration, Label: "For", Default: "0s", Order: 2,
					Description: "How long before it moves back to the connection it has now. Empty or 0s: it stays."},
			},
		},
		{
			ID: "switch_connection", Op: 22, Label: "Switch connection", Default: true,
			Description: "Moves the minion to another of its connections, once that one answers; it stays on the one it has if not.",
			Action:      protocol.ActionSwitchConnection,
			Params: []protocol.FieldSpec{
				{Key: "conn", Num: 1, Type: protocol.FieldInt, Format: protocol.FormatConnection, Label: "Connection",
					Required: true, Min: 1, Order: 1, Description: "The connection to move to."},
				{Key: "for", Num: 2, Type: protocol.FieldDuration, Label: "For", Default: "0s", Order: 2,
					Description: "How long before it moves back to the connection it has now. Empty or 0s: it stays."},
			},
		},
		{
			ID: "edit_connection", Op: 21, Label: "Edit connection", Default: true,
			Description: "Changes one of the minion's connections in place: its settings, its kind or its channel. The one in use goes on with the new settings from the next exchange; the edit lasts until the minion restarts.",
			Action:      protocol.ActionEditConnection,
			Params: []protocol.FieldSpec{
				{Key: "conn", Num: 1, Type: protocol.FieldInt, Format: protocol.FormatConnection, Label: "Connection",
					Required: true, Min: 1, Order: 1, Description: "The connection to change."},
				{Key: "connection", Num: 2, Type: protocol.FieldStructured, Format: protocol.FormatConnection, Label: "New connection",
					Required: true, Order: 2, Description: "The connection it becomes, whole: its channel, kind, name, params and values."},
			},
		},
		{
			ID: "add_connection", Op: 23, Label: "Add connection", Default: true,
			Description: "Gives the minion a connection it did not have, after its others; it stays on the one it uses unless told to switch. The connection lasts until the minion restarts.",
			Action:      protocol.ActionAddConnection,
			Params: []protocol.FieldSpec{
				{Key: "connection", Num: 1, Type: protocol.FieldStructured, Format: protocol.FormatConnection, Label: "Connection",
					Required: true, Order: 1, Description: "The connection to add, whole: its channel, kind, name, params and values."},
				{Key: "switch", Num: 2, Type: protocol.FieldBool, Label: "Switch to it", Default: false, Order: 2,
					Description: "Move to the new connection once it is added."},
			},
		},
		{
			ID: "remove_connection", Op: 24, Label: "Remove connection", Default: true,
			Description: "Takes one of the minion's connections out, the ones after it moving up a place; never the one it uses, nor its only one. The removal lasts until the minion restarts.",
			Action:      protocol.ActionRemoveConnection,
			Params: []protocol.FieldSpec{
				{Key: "conn", Num: 1, Type: protocol.FieldInt, Format: protocol.FormatConnection, Label: "Connection",
					Required: true, Min: 1, Order: 1, Description: "The connection to take out."},
			},
		},
		{
			ID: "volumes", Op: 13, Label: "List volumes", Default: true,
			Description: "Lists the host's drives (Windows) or mounted file systems (Linux), with their kind, label, file system and space; the file browser shows them as its roots.",
			Action:      protocol.ActionListVolumes,
			Result:      protocol.ResultVolumes,
		},
		{
			ID: "screenshot", Op: 20, Label: "Take a screenshot",
			Description: "Takes a picture of the host's screen, every screen in one picture or one of them, and sends it to core, which keeps it with a thumbnail. Windows: the desktop of the session the minion runs in (a service, in session 0, has none); Linux: an X display's (Wayland gives none).",
			Result:      protocol.ResultScreenshot,
			Params: []protocol.FieldSpec{
				{Key: "screen", Num: 1, Type: protocol.FieldInt, Label: "Screen", Default: 0, Min: 0, Max: 16, Order: 1,
					Description: "0: every screen in one picture; 1: the main screen; 2 and on: the others, in the host's order."},
				{Key: "format", Num: 2, Type: protocol.FieldEnum, Label: "Format", Default: "png", Order: 2,
					Options: []protocol.EnumOption{
						{Value: "png", Label: "PNG", Description: "Every pixel as it is."},
						{Value: "jpeg", Label: "JPEG", Description: "Smaller, for a slow connection."},
					}},
				{Key: "quality", Num: 3, Type: protocol.FieldInt, Label: "JPEG quality", Default: 85, Min: 1, Max: 100, Order: 3,
					When: &protocol.FieldCondition{Key: "format", Values: []string{"jpeg"}}},
				{Key: "x_display", Num: 4, Type: protocol.FieldString, Label: "X display", MaxLength: 255, Order: 10, Advanced: true,
					Description: "Linux: the X display to take, :1 say; empty for the minion's DISPLAY, else :0. Windows has no use for it."},
			},
		},
		{
			ID: "ps", Op: 25, Label: "List processes", Default: true,
			Description: "Lists the host's processes: on Linux those the minion sees (its PID namespace: a container's own), on Windows every session's. A process the minion may not open has what it could read of it, its pid and name at least. Core shows them as a tree, the minion's own marked.",
			Action:      protocol.ActionListProcesses,
			Result:      protocol.ResultProcessList,
		},
		{
			ID: "kill", Op: 26, Label: "Kill a process",
			Description: "Ends a process on the minion's host; never one that took the pid since the list was read, when the list said when the process started. Its own process the minion ends last, once core has the task's end.",
			Action:      protocol.ActionKillProcess,
			Params: []protocol.FieldSpec{
				{Key: "pid", Num: 1, Type: protocol.FieldInt, Label: "PID", Required: true, Min: 1, Order: 1},
				{Key: "started", Num: 2, Type: protocol.FieldInt, Label: "Started", Default: 0, Min: 0, Order: 2,
					Description: "When it started, unix seconds, as a process list says: a process with the pid that started at another second is not ended. 0: whatever has the pid."},
				{Key: "force", Num: 3, Type: protocol.FieldBool, Label: "Force", Default: false, Order: 3,
					Description: "End it at once (SIGKILL), without letting it clean up; unticked, it is asked to end (SIGTERM), and may not. Windows ends it at once either way."},
			},
		},
		{
			ID: "env", Op: 27, Label: "List environment variables", Default: true,
			Description: "Lists the minion's environment variables, each name and value, by name: a table.",
			Result:      protocol.ResultTable,
		},
		{
			ID: "ifaces", Op: 28, Label: "List network interfaces", Default: true,
			Description: "Lists the host's network interfaces: each one's name, index, MAC, addresses with their prefix lengths, MTU and flags (up, loopback, ...): a table.",
			Result:      protocol.ResultTable, Postprocess: true, APIScopes: []string{protocol.ScopeMachinesWrite},
		},
		{
			ID: "netstat", Op: 29, Label: "List sockets", Default: true,
			Description: "Lists the host's TCP and UDP sockets, IPv4 and IPv6: each one's local and remote address and port, its state, and the process that holds it where the minion may see it (on Linux, its own user's unless it runs as root): a table.",
			Result:      protocol.ResultTable,
		},
		{
			ID: "routes", Op: 30, Label: "List routes", Default: true,
			Description: "Lists the host's routing table, IPv4 and IPv6: each route's destination, gateway (empty on the link), interface, metric and flags (Linux) or protocol (Windows): a table.",
			Result:      protocol.ResultTable, Postprocess: true, APIScopes: []string{protocol.ScopeMachinesWrite},
		},
		{
			ID: "arp", Op: 31, Label: "List neighbours (ARP)", Default: true,
			Description: "Lists the host's neighbours, IPv4's (ARP) and IPv6's (NDP): each one's address, MAC, interface, state and whether it is a router: a table.",
			Result:      protocol.ResultTable,
		},
		{
			ID: "logons", Op: 32, Label: "List logons", Default: true,
			Description: "Lists who is logged on to the host: each session's user, terminal or station, type, state, where it comes from, when it started and its leading process (Linux: logind's sessions, else utmp; Windows: every session that holds a user): a table.",
			Result:      protocol.ResultTable, Postprocess: true, APIScopes: []string{protocol.ScopeMachinesWrite},
		},
		{
			ID: "software", Op: 33, Label: "List installed software", Default: true,
			Description: "Lists what is installed on the host: each package's or program's name, version, publisher, architecture, install day and size (Linux: dpkg, apk, pacman and rpm's databases; Windows: the registry's uninstall keys, as Apps & features lists them): a table.",
			Result:      protocol.ResultTable,
		},
		{
			ID: "battery", Op: 34, Label: "Watch the battery",
			Description: "Watches the host's battery until stopped: an event as its level reaches another step (80%, 70%, ...: falling or rising a whole step, so a level that wavers says it once), with whether it charges, and one as the power source changes (the charger plugged in or out); both at the start. Linux: the power supplies in sysfs; Windows: GetSystemPowerStatus. A host with no battery ends the task at once. Events the minion cannot send yet wait (10000 at most, the oldest dropped and counted). It holds a place in the minion's max tasks while it runs.",
			Result:      protocol.ResultEventSequence,
			Params: []protocol.FieldSpec{
				{Key: "step", Num: 1, Type: protocol.FieldInt, Label: "Step", Default: 10, Min: 1, Max: 50, Order: 1,
					Description: "Percent: an event each time the level reaches another multiple of it."},
				{Key: "interval", Num: 2, Type: protocol.FieldDuration, Label: "Read every", Default: "5s", Order: 2,
					Description: "How often the minion reads the battery (1s at least): an event's time is its reading's."},
				{Key: "for", Num: 3, Type: protocol.FieldDuration, Label: "For", Default: "0s", Order: 3,
					Description: "How long it watches. Empty or 0s: until the task is cancelled."},
			},
		},
		{
			ID: "audio_inputs", Op: 36, Label: "List audio inputs", Default: true,
			Description: "Lists the inputs Listen to the microphone may record: each one's input (what its Input param takes), its name, its kind (capture, or a sink's monitor: the sound the host plays), whether it is the default, its state, mute, active port (unplugged or not), bus, channels and rate: a table. Linux: the sound server (PulseAudio, or PipeWire's) of the minion's user; Windows: waveIn's devices (names cut to 31 characters), the default marked.",
			Result:      protocol.ResultTable,
			RowActions: []protocol.TableRowAction{{
				ID:      "listen",
				Label:   "Listen",
				Command: "microphone",
				Params: []protocol.TableRowParam{
					{Param: "device", Columns: []string{"name", "input"}},
					{Param: "channels", Column: "channels"},
					{Param: "rate", Column: "rate"},
				},
			}},
		},
		{
			ID: "microphone", Op: 35, Label: "Listen to the microphone",
			Description: "Streams what the host's microphone hears, live, until stopped: one audio track of 16-bit samples (pcm_s16le), a frame each 50 ms, played in the task's Live tab and recorded. Linux: the sound server (PulseAudio, or PipeWire's) of the minion's user, which a service's user usually lacks; a sink's monitor (\"Monitor of ...\") is the sound the host plays. Windows: waveIn (the default input, or the one named). Frames the link does not carry wait 10 s at most, the oldest dropped and counted. It holds a place in the minion's max tasks while it runs.",
			Result:      protocol.ResultMediaStream,
			Params: []protocol.FieldSpec{
				{Key: "rate", Num: 1, Type: protocol.FieldEnum, Label: "Sample rate", Default: "16000", Order: 1,
					Options: []protocol.EnumOption{{Value: "8000", Label: "8 kHz (phone)"}, {Value: "16000", Label: "16 kHz (voice)"},
						{Value: "24000", Label: "24 kHz"}, {Value: "44100", Label: "44.1 kHz (CD)"}, {Value: "48000", Label: "48 kHz"}},
					Description: "16 kHz mono sends 32 KB a second; 48 kHz stereo, 192 KB."},
				{Key: "channels", Num: 2, Type: protocol.FieldEnum, Label: "Channels", Default: "1", Order: 2,
					Options: []protocol.EnumOption{{Value: "1", Label: "Mono"}, {Value: "2", Label: "Stereo"}}},
				{Key: "device", Num: 3, Type: protocol.FieldString, Label: "Input", MaxLength: 255, Order: 3,
					Description: "A part of the input's name, any case (\"usb\", \"monitor of\"): one input must match it, else the task fails naming the host's inputs. List audio inputs shows them. Empty: the host's default input."},
				{Key: "for", Num: 4, Type: protocol.FieldDuration, Label: "For", Default: "0s", Order: 4,
					Description: "How long it listens. Empty or 0s: until the task is stopped (or core stops it, no one watching)."},
			},
		},
		{
			ID: "screen_stream", Op: 39, Label: "Watch the screen",
			Description: "Streams the host's screen, live, until stopped: one video track of JPEG pictures (mjpeg, made by the minion) of every screen or one of them, at the rate asked, made smaller as asked, played in the task's Live tab and recorded (a video, H.264). A screen that does not change sends a picture each 2 s. Windows: the desktop of the session the minion runs in, by GDI (a service, in session 0, has none); Linux: an X display's (Wayland gives none). The mouse pointer is not in the pictures. It holds a place in the minion's max tasks while it runs.",
			Result:      protocol.ResultMediaStream,
			Params: []protocol.FieldSpec{
				{Key: "screen", Num: 1, Type: protocol.FieldInt, Label: "Screen", Default: 0, Min: 0, Max: 16, Order: 1,
					Description: "0: every screen in one picture; 1: the main screen; 2 and on: the others, in the host's order."},
				{Key: "rate", Num: 2, Type: protocol.FieldEnum, Label: "Pictures a second", Default: "5", Order: 2,
					Options: []protocol.EnumOption{{Value: "1", Label: "1"}, {Value: "2", Label: "2"}, {Value: "5", Label: "5"},
						{Value: "10", Label: "10"}, {Value: "15", Label: "15"}},
					Description: "At most: a large screen takes the minion some 40 ms a picture."},
				{Key: "scale", Num: 3, Type: protocol.FieldEnum, Label: "Size", Default: "100", Order: 3,
					Options: []protocol.EnumOption{{Value: "100", Label: "100%"}, {Value: "75", Label: "75%"}, {Value: "50", Label: "50%"},
						{Value: "25", Label: "25%"}},
					Description: "Of the screen's: smaller sends less, and takes the minion less."},
				{Key: "quality", Num: 4, Type: protocol.FieldInt, Label: "JPEG quality", Default: 70, Min: 10, Max: 95, Order: 4, Advanced: true},
				{Key: "x_display", Num: 5, Type: protocol.FieldString, Label: "X display", MaxLength: 255, Order: 10, Advanced: true,
					Description: "Linux: the X display to take, :1 say; empty for the minion's DISPLAY, else :0. Windows has no use for it."},
				{Key: "for", Num: 6, Type: protocol.FieldDuration, Label: "For", Default: "0s", Order: 5,
					Description: "How long it streams. Empty or 0s: until the task is stopped (or core stops it, no one watching)."},
			},
		},
		{
			ID: "video_inputs", Op: 38, Label: "List cameras", Default: true,
			Description: "Lists the cameras Watch the webcam may stream: each one's name (what its Camera param takes), its device path (Linux), the formats it gives (MJPG, YUYV, NV12...), its pictures' sizes, its fastest rate, its bus (Linux), and the one taken when Camera is left out: a table. Linux: Video4Linux's capture devices; Windows: Media Foundation's, their formats read without starting them.",
			Result:      protocol.ResultTable,
			RowActions: []protocol.TableRowAction{{
				ID:      "watch",
				Label:   "Watch",
				Command: "webcam",
				Params: []protocol.TableRowParam{
					{Param: "device", Columns: []string{"path", "camera"}},
					{Param: "size", Column: "sizes"},
					{Param: "rate", Column: "fps"},
				},
			}},
		},
		{
			ID: "webcam", Op: 37, Label: "Watch the webcam",
			Description: "Streams what the host's camera sees, live, until stopped: one video track of JPEG pictures (mjpeg: the camera's own where it gives them, else made by the minion), at the size nearest the one asked and the rate asked, played in the task's Live tab and recorded (a video, H.264). Linux: Video4Linux (/dev/video*, the minion's user in the video group); Windows: Media Foundation. Pictures the link does not carry wait 10 s at most, the oldest dropped and counted. It holds a place in the minion's max tasks while it runs.",
			Result:      protocol.ResultMediaStream,
			Params: []protocol.FieldSpec{
				{Key: "size", Num: 1, Type: protocol.FieldString, Label: "Size", Default: "640x480", Order: 1,
					Pattern:   `^[1-9][0-9]{1,3}x[1-9][0-9]{1,3}$`,
					MaxLength: 16,
					Options: []protocol.EnumOption{
						{Value: "320x180", Label: "320×180 (16:9)"},
						{Value: "320x240", Label: "320×240 (4:3)"},
						{Value: "640x360", Label: "640×360 (16:9)"},
						{Value: "640x480", Label: "640×480 (4:3)"},
						{Value: "848x480", Label: "848×480 (16:9)"},
						{Value: "960x540", Label: "960×540 (qHD)"},
						{Value: "1280x720", Label: "1280×720 (HD)"},
						{Value: "1920x1080", Label: "1920×1080 (Full HD)"},
					},
					Description: "Width×height (e.g. 640x480, 960x540, 1280x720); the camera's nearest mode is taken. 640×480 at 10 a second sends about 500 KB a second."},
				{Key: "rate", Num: 2, Type: protocol.FieldEnum, Label: "Pictures a second", Default: "10", Order: 2,
					Options: []protocol.EnumOption{{Value: "1", Label: "1"}, {Value: "2", Label: "2"}, {Value: "5", Label: "5"},
						{Value: "10", Label: "10"}, {Value: "15", Label: "15"}, {Value: "30", Label: "30"}},
					Description: "At most: a camera in the dark gives fewer."},
				{Key: "device", Num: 3, Type: protocol.FieldString, Label: "Camera", MaxLength: 255, Order: 3,
					Description: "A part of the camera's name, any case (or, on Linux, its /dev/video path): one camera must match it, else the task fails naming the host's cameras. List cameras shows them. Empty: the first."},
				{Key: "quality", Num: 4, Type: protocol.FieldInt, Label: "JPEG quality", Default: 75, Min: 10, Max: 95, Order: 4, Advanced: true,
					Description: "Of the pictures the minion makes (a camera with no JPEG of its own): 10 to 95."},
				{Key: "for", Num: 5, Type: protocol.FieldDuration, Label: "For", Default: "0s", Order: 5,
					Description: "How long it watches. Empty or 0s: until the task is stopped (or core stops it, no one watching)."},
			},
		},
		{
			ID: "feedback", Op: 14, Label: "Send feedback",
			Description: "Sends a warning or an error of your words as the minion's own feedback, to try the mechanic: it shows in the session's Feedback.",
			Params: []protocol.FieldSpec{
				{Key: "level", Num: 1, Type: protocol.FieldEnum, Label: "Level", Default: "warning", Order: 1,
					Options: []protocol.EnumOption{{Value: "warning", Label: "Warning"}, {Value: "error", Label: "Error"}}},
				{Key: "message", Num: 2, Type: protocol.FieldString, Label: "Message", Required: true, Order: 2},
			},
		},
		{
			ID: "tunnel", Op: 15, Label: "Tunnel",
			Description: "Opens a tunnel through the minion's host on one of core's operational ports: a SOCKS proxy, an HTTP proxy, a port forward or a terminal, as its front says. Each connection a tool makes through it, the minion makes from its host; a terminal's, a shell (or the program it says) on the host. It runs until stopped.",
			Action:      protocol.ActionTunnel,
			// TCP connections (from a source address, TLS on top), UDP
			// associations (SOCKS UDP ASSOCIATE), unix sockets, named pipes
			// (Windows' alone: its target says), processes (the terminal
			// front: a PTY, a ConPTY, else pipes), accepts (SOCKS BIND) and
			// pings (the VPN front's: an unprivileged ICMP socket, a raw one,
			// Windows' IcmpSendEcho).
			Opens: []string{protocol.OpenTCP, protocol.OpenUDP, protocol.OpenUnix, protocol.OpenPipe, protocol.OpenSource, protocol.OpenTLS,
				protocol.OpenProcess, protocol.OpenAccept, protocol.OpenICMP},
			// Core adds the front, the port, a forward's or a desktop's
			// destination (and a desktop's login), when it stops the tunnel
			// idle (stop_idle, 1h) and the bandwidth cap
			// (protocol.TunnelCoreParams): no num, never sent. Its own are
			// seldom changed (Advanced); a terminal connects to nothing, so
			// the timeout is the other fronts' alone.
			Params: []protocol.FieldSpec{
				{Key: "timeout", Num: 2, Type: protocol.FieldDuration, Label: "Connect timeout", Default: "10s", Order: 10, Advanced: true,
					Description: "How long the minion tries to connect to a destination.",
					When: &protocol.FieldCondition{Key: protocol.ParamFront,
						Values: append([]string{protocol.FrontSOCKS, protocol.FrontHTTP, protocol.FrontForward, protocol.FrontVPN}, protocol.DesktopFronts()...)}},
				{Key: "max_streams", Num: 3, Type: protocol.FieldInt, Label: "Connections at once", Default: 256, Min: 1, Max: 4096, Order: 11,
					Advanced: true, Description: "How many of the tools' connections the tunnel carries at once."},
			},
		},
		{
			ID: "reverse_tunnel", Op: 17, Label: "Reverse tunnel",
			Description: "Listens on a port of the minion's host, TCP or UDP: each connection to it (each address datagrams come from), core connects to a destination from its own network (an operator's handler, a server core reaches): a reverse port forward. The minion never learns where. It runs until stopped.",
			Action:      protocol.ActionReverseTunnel,
			Opens:       []string{protocol.OpenTCP, protocol.OpenUDP},
			// Core adds the destination, when it stops the tunnel idle
			// (stop_idle, never by default) and the bandwidth cap
			// (protocol.TunnelCoreParams): no num, never sent. Its one
			// front, a forward, no param names.
			Params: []protocol.FieldSpec{
				{Key: "bind", Num: 1, Type: protocol.FieldString, Label: "Listen address", Default: "0.0.0.0", MaxLength: 255, Order: 1,
					Description: "The address the minion listens on: 0.0.0.0 for all of its host's, 127.0.0.1 for its host alone."},
				{Key: "listen", Num: 2, Type: protocol.FieldInt, Label: "Listen port", Required: true, Min: 0, Max: 65535, Order: 2,
					Description: "The port on the minion's host: 0 for any free one."},
				{Key: "udp", Num: 5, Type: protocol.FieldBool, Label: "UDP", Default: false, Order: 3,
					Description: "Listen for UDP datagrams instead: a stream for each address they come from, ending after two minutes without a datagram either way."},
				{Key: "timeout", Num: 3, Type: protocol.FieldDuration, Label: "Connect timeout", Default: "10s", Order: 10, Advanced: true,
					Description: "How long core tries to connect to a destination; a connection to the minion waits that long, and 30 s more, for it."},
				{Key: "max_streams", Num: 4, Type: protocol.FieldInt, Label: "Connections at once", Default: 256, Min: 1, Max: 4096, Order: 11,
					Advanced: true, Description: "How many connections (UDP: addresses) the tunnel carries at once: one past it is reset (a new address's datagrams, dropped)."},
			},
		},
		{
			ID: "delegate", Op: 18, Label: "Delegate",
			Description: "Carries other minions' messages: while it runs, core opens the targets that name this session as their delegate through it, and the minion dials each from its host as the TCP channel would (a minion listening for the TCP channel, in a network only this host reaches). Core starts it itself when such a target needs it; it runs until stopped.",
			Action:      protocol.ActionDelegate,
			// It serves what the minion speaks the other end of: the TCP
			// channel's framing. Core adds stop_idle (1h): no num, never
			// sent.
			Serves: []protocol.ChannelVersions{{ModuleName: "tcp", Versions: []int{1}, Kinds: []string{protocol.KindBindPersistent}}},
			Kinds:  []string{protocol.KindReverseCall, protocol.KindReversePersistent, protocol.KindBindPersistent},
		},
		{
			ID: "reverse_delegate", Op: 19, Label: "Reverse delegate",
			Description: "Carries other minions' messages the other way: while it runs, the minion listens on a port of its host as the TCP channel does, and minions built with this host's address for their tcp connection dial it (reverse-persistent: each stays connected; reverse-call: a connection for each exchange). It runs until stopped.",
			Action:      protocol.ActionReverseDelegate,
			// Core adds stop_idle (never by default): no num, never sent.
			Serves: []protocol.ChannelVersions{{ModuleName: "tcp", Versions: []int{1},
				Kinds: []string{protocol.KindReverseCall, protocol.KindReversePersistent}}},
			Kinds: []string{protocol.KindReverseCall, protocol.KindReversePersistent, protocol.KindBindPersistent},
			Params: []protocol.FieldSpec{
				{Key: "bind", Num: 1, Type: protocol.FieldString, Label: "Listen address", Default: "0.0.0.0", MaxLength: 255, Order: 1,
					Description: "The address the minion listens on: 0.0.0.0 for all of its host's."},
				{Key: "listen", Num: 2, Type: protocol.FieldInt, Label: "Listen port", Required: true, Min: 1, Max: 65535, Order: 2,
					Description: "The port the minions it carries dial: their tcp connection's port."},
				{Key: "kind", Num: 3, Type: protocol.FieldEnum, Label: "Kind", Default: protocol.KindReversePersistent, Order: 3,
					Description: "How the minions it carries are built: connected (reverse-persistent), or a connection for each exchange (reverse-call).",
					Options: []protocol.EnumOption{{Value: protocol.KindReversePersistent, Label: "Reverse-persistent"},
						{Value: protocol.KindReverseCall, Label: "Reverse-call"}}},
				{Key: "max_connections", Num: 4, Type: protocol.FieldInt, Label: "Connections at once", Default: 16, Min: 1, Max: 256, Order: 10,
					Advanced: true, Description: "Minions it carries at once (calls under way, for reverse-call): one past it is closed."},
			},
		},
		{
			ID: "run_script", Op: 40, Label: "Run a script", Default: true,
			Description: "Runs a script (uploaded file or inline source) filelessly via stdin. Factory preprocess picks the interpreter and builds the wire invocation; postprocess normalizes output, auto-parses JSON into Data, and can enrich the session machine.",
			Preprocess:  true, Postprocess: true, APIScopes: []string{protocol.ScopeMachinesWrite},
			Params: []protocol.FieldSpec{
				{Key: "script", Type: protocol.FieldFile, Label: "Script file", MaxSize: maxRunScriptBytes, Order: 1,
					Description: "Uploaded script file to execute (give either Script file or Source)."},
				{Key: "source", Type: protocol.FieldString, Label: "Source", MaxLength: maxRunScriptBytes, Order: 2,
					Description: "Inline script text to execute (give either Script file or Source)."},
				{Key: "interpreter", Type: protocol.FieldEnum, Label: "Interpreter", Default: "auto", Order: 3,
					Options: []protocol.EnumOption{
						{Value: "auto", Label: "Auto (shebang / extension / OS)"},
						{Value: "sh", Label: "sh"},
						{Value: "bash", Label: "bash"},
						{Value: "python3", Label: "python3"},
						{Value: "powershell", Label: "PowerShell"},
						{Value: "cmd", Label: "cmd.exe"},
					}},
				{Key: "args", Type: protocol.FieldString, Label: "Arguments", MaxLength: 4096, Order: 4,
					Description: "Optional arguments passed to the script."},
				{Key: "timeout", Type: protocol.FieldDuration, Label: "Timeout", Default: "30s", Order: 5},
				{Key: "enrich_machine", Type: protocol.FieldBool, Label: "Enrich session machine", Default: false, Order: 6,
					Description: "Parse supported recon output and an optional top-level machine_enrichment JSON object into the session's Findings machine."},
			},
			WireParams: []protocol.FieldSpec{
				{Key: "program", Num: 1, Type: protocol.FieldString, Required: true},
				{Key: "argv", Num: 2, Type: protocol.FieldStringList},
				{Key: "stdin", Num: 3, Type: protocol.FieldString},
				{Key: "timeout", Num: 4, Type: protocol.FieldDuration, Default: "30s"},
			},
		},
		{
			ID: "reg_users", Op: 41, Label: "List registry user hives", Default: true,
			Targets:     []string{"windows-exe"},
			Description: "Lists Windows user profiles from ProfileList and whether each user's HKCU hive is currently loaded in HKEY_USERS.",
			Action:      protocol.ActionListRegUsers,
			Result:      protocol.ResultRegUsers,
		},
		{
			ID: "reg_ls", Op: 42, Label: "List registry key", Default: true,
			Targets:     []string{"windows-exe"},
			Description: "Lists a Windows registry key's subkeys and values into the registry browser.",
			Action:      protocol.ActionListRegKey,
			Result:      protocol.ResultRegKey,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Key path", Required: true, Order: 1,
					Description: `Registry key path starting with a hive (HKLM, HKCU, HKCR, HKU, HKCC), e.g. HKLM\SOFTWARE.`},
				{Key: "user", Num: 2, Type: protocol.FieldString, Label: "User (for HKCU)", Default: "", Order: 2,
					Description: `Optional SID or DOMAIN\user to target another user's HKCU hive (empty uses the minion's own token).`},
			},
		},
		{
			ID: "reg_walk", Op: 43, Label: "Walk registry", Default: true,
			Targets:     []string{"windows-exe"},
			Description: "Walks a Windows registry key and its subkeys breadth first, streaming listings into the registry browser.",
			Action:      protocol.ActionWalkReg,
			Result:      protocol.ResultRegWalk,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Key path", Required: true, Order: 1},
				{Key: "user", Num: 2, Type: protocol.FieldString, Label: "User (for HKCU)", Default: "", Order: 2},
				{Key: "depth", Num: 3, Type: protocol.FieldInt, Label: "Depth", Default: 5, Min: 0, Order: 3,
					Description: "How many levels of subkeys to descend; 0 for no limit."},
				{Key: "max_keys", Num: 4, Type: protocol.FieldInt, Label: "At most", Default: 10000, Min: 0, Order: 4,
					Description: "Maximum keys to visit before stopping; 0 for no limit."},
			},
		},
		{
			ID: "reg_search", Op: 44, Label: "Search registry", Default: true,
			Targets:     []string{"windows-exe"},
			Description: "Searches a Windows registry subtree on the host by substring or glob (*, ?), streaming matching keys and values into the registry browser.",
			Action:      protocol.ActionSearchReg,
			Result:      protocol.ResultRegWalk,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Root key", Required: true, Order: 1},
				{Key: "query", Num: 2, Type: protocol.FieldString, Label: "Query", Required: true, Order: 2,
					Description: "Case-insensitive substring, or glob when containing * or ?."},
				{Key: "user", Num: 3, Type: protocol.FieldString, Label: "User (for HKCU)", Default: "", Order: 3},
				{Key: "depth", Num: 4, Type: protocol.FieldInt, Label: "Depth", Default: 0, Min: 0, Order: 4,
					Description: "How many levels of subkeys to descend; 0 for no limit."},
				{Key: "max_matches", Num: 5, Type: protocol.FieldInt, Label: "Max matches", Default: 1000, Min: 0, Order: 5,
					Description: "Maximum matches before stopping; 0 for no limit."},
			},
		},
		{
			ID: "reg_create_key", Op: 45, Label: "Create registry key", Default: true,
			Targets:     []string{"windows-exe"},
			Description: "Creates a Windows registry key and any missing ancestor keys.",
			Action:      protocol.ActionCreateRegKey,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Key path", Required: true, Order: 1},
				{Key: "user", Num: 2, Type: protocol.FieldString, Label: "User (for HKCU)", Default: "", Order: 2},
			},
		},
		{
			ID: "reg_delete_key", Op: 46, Label: "Delete registry key", Default: true,
			Targets:     []string{"windows-exe"},
			Description: "Deletes a Windows registry key (recursively when requested; hive roots are refused).",
			Action:      protocol.ActionDeleteRegKey,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Key path", Required: true, Order: 1},
				{Key: "recursive", Num: 2, Type: protocol.FieldBool, Label: "Recursive", Default: false, Order: 2,
					Description: "Delete subkeys and values under the key as well."},
				{Key: "user", Num: 3, Type: protocol.FieldString, Label: "User (for HKCU)", Default: "", Order: 3},
			},
		},
		{
			ID: "reg_set_value", Op: 47, Label: "Set registry value", Default: true,
			Targets:     []string{"windows-exe"},
			Description: "Creates or updates a value on a Windows registry key (creates the key if missing).",
			Action:      protocol.ActionSetRegValue,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Key path", Required: true, Order: 1},
				{Key: "name", Num: 2, Type: protocol.FieldString, Label: "Value name", Default: "", Order: 2,
					Description: "Empty for the key's (Default) value."},
				{Key: "value", Num: 3, Type: protocol.FieldStructured, Format: protocol.FormatRegValue, Label: "Value", Required: true, Order: 3},
				{Key: "user", Num: 4, Type: protocol.FieldString, Label: "User (for HKCU)", Default: "", Order: 4},
			},
		},
		{
			ID: "reg_delete_value", Op: 48, Label: "Delete registry value", Default: true,
			Targets:     []string{"windows-exe"},
			Description: "Deletes a value from a Windows registry key.",
			Action:      protocol.ActionDeleteRegValue,
			Params: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString, Label: "Key path", Required: true, Order: 1},
				{Key: "name", Num: 2, Type: protocol.FieldString, Label: "Value name", Default: "", Order: 2,
					Description: "Empty for the key's (Default) value."},
				{Key: "user", Num: 3, Type: protocol.FieldString, Label: "User (for HKCU)", Default: "", Order: 3},
			},
		},
		{
			ID: "mass_download", Op: 49, Label: "Mass download files",
			Description: "Downloads multiple regular files to core: either by walking a directory with filters, or from an uploaded file list (CSV/TSV exported from the file browser, or plain .txt with one path per line).",
			Result:      protocol.ResultMassFileDownload,
			Preprocess:  true,
			Params: []protocol.FieldSpec{
				{
					Key: "mode", Type: protocol.FieldEnum, Label: "Source", Default: "walk", Required: true, Order: 1,
					Description: "Walk a directory with filters, or download explicit paths from an uploaded file.",
					Options: []protocol.EnumOption{
						{Value: "walk", Label: "Walk & filter", Description: "Walk a folder and download files matching the filters."},
						{Value: "list", Label: "File list", Description: "Download paths listed in an uploaded CSV, TSV, or TXT file."},
					},
				},
				{Key: "path", Type: protocol.FieldString, Label: "Root folder", Required: true, Order: 2,
					When:        &protocol.FieldCondition{Key: "mode", Values: []string{"walk"}},
					Description: "Directory to start walking from (local path or SMB \\\\host / \\\\host\\share)."},
				{
					Key: "extension_presets", Type: protocol.FieldEnumList, Label: "Extension presets", Default: []any{}, Order: 3,
					When:        &protocol.FieldCondition{Key: "mode", Values: []string{"walk"}},
					Description: "Multi-select preset groups of extensions; combined with Extra extensions below (leave both empty for all files).",
					Options: []protocol.EnumOption{
						{Value: "documents", Label: "Documents", Description: ".pdf, .doc(x), .xls(x), .ppt(x), .odt, .ods, .rtf, .txt, .csv, .md"},
						{Value: "credentials", Label: "Credentials & keys", Description: ".kdbx, .kdb, .key, .pem, .pfx, .p12, .ppk, .rdp, .ovpn, .jks, .env"},
						{Value: "configs", Label: "Configs & scripts", Description: ".conf, .cfg, .ini, .yaml, .yml, .json, .xml, .toml, .ps1, .bat, .sh"},
						{Value: "databases", Label: "Databases & backups", Description: ".sql, .sqlite, .sqlite3, .db, .mdb, .accdb, .bak, .dump"},
						{Value: "archives", Label: "Archives", Description: ".zip, .7z, .rar, .tar, .gz, .tgz, .bz2, .xz"},
						{Value: "mail", Label: "Mail", Description: ".pst, .ost, .eml, .msg, .mbox"},
						{Value: "source", Label: "Source code", Description: ".go, .py, .js, .ts, .java, .cs, .cpp, .c, .h, .rb, .php, .rs"},
					},
				},
				{Key: "extensions", Type: protocol.FieldString, Label: "Extra extensions", Default: "", Order: 4,
					When:        &protocol.FieldCondition{Key: "mode", Values: []string{"walk"}},
					Description: "Additional comma-separated extensions not covered by presets (e.g. pdf, .docx, custom); leave presets and this empty to match all."},
				{Key: "max_days", Type: protocol.FieldInt, Label: "Max age (days)", Min: 0, Default: 0, Order: 5,
					When:        &protocol.FieldCondition{Key: "mode", Values: []string{"walk"}},
					Description: "Only files modified within this many days; 0 for no limit."},
				{Key: "max_size", Type: protocol.FieldBytes, Label: "Max file size", Min: 0, Default: 0, Order: 6,
					When:        &protocol.FieldCondition{Key: "mode", Values: []string{"walk"}},
					Description: "Skip files larger than this; 0 for no limit."},
				{Key: "file_list", Type: protocol.FieldFile, Label: "File list", Required: true, Order: 2,
					Accept:      []string{".csv", ".tsv", ".txt", "text/csv", "text/tab-separated-values", "text/plain"},
					MaxSize:     maxMassDownloadListBytes,
					When:        &protocol.FieldCondition{Key: "mode", Values: []string{"list"}},
					Description: "CSV/TSV exported from the file browser (uses the path column) or plain text with one file path per line."},
				{Key: protocol.ParamMaxRate, Type: protocol.FieldBytes, Label: "Max speed", Unit: "B/s", Min: 0, Default: 0, Order: 7,
					Description: "The most files move, bytes a second; 0 for no cap."},
				{Key: "progress_file", Type: protocol.FieldFile, Label: "Progress file (resume)", Order: 8,
					Accept:      []string{".txt", ".csv", ".tsv", "text/plain", "text/csv", "text/tab-separated-values"},
					MaxSize:     maxMassDownloadListBytes,
					Description: "Optional progress.txt exported from an earlier mass_download task (or concatenated from several runs); files already listed in it are skipped."},
				smbCredentialParam(0, 9),
			},
			WireParams: []protocol.FieldSpec{
				{Key: "path", Num: 1, Type: protocol.FieldString},
				{Key: "extensions", Num: 2, Type: protocol.FieldStringList, Default: []any{}},
				{Key: "max_days", Num: 3, Type: protocol.FieldInt, Min: 0, Default: 0},
				{Key: "max_size", Num: 4, Type: protocol.FieldBytes, Min: 0, Default: 0},
				{Key: protocol.ParamMaxRate, Num: 5, Type: protocol.FieldBytes, Unit: "B/s", Min: 0, Default: 0},
				smbCredentialParam(6, 6),
				{Key: "paths", Num: 7, Type: protocol.FieldStringList},
				{Key: "skip_hashes", Num: 8, Type: protocol.FieldString},
			},
		},
	},
	// What BOB runs itself, never a minion, in every session of its builds
	// (factory_commands.go): no build picks one, and adding one needs no new
	// version.
	FactoryCommands: []protocol.FactoryCommand{buildInfoCommand, sessionInfoCommand},
	// What the minion's exit codes mean (minion/exits.go, which
	// exits_test.go checks against these): it exits with one when it cannot
	// start. Once running it goes on until stopped, and exit ends it with 0.
	// Each build's minion exits with codes of its own, drawn by core, but
	// for 1 and 2: Go's, which the runtime and libraries exit with too.
	ErrorCodesPerBuild: true,
	ErrorCodes: []protocol.ErrorCode{
		{Code: 1, Label: "Could not start", Description: "For a reason without a code of its own: the minion's log says which.", Fixed: true},
		{Code: 2, Label: "Crashed", Description: "Go's own exit code: a panic no task recovered, or a fatal error of the Go runtime " +
			"(out of memory, say). A bug in the minion: its output says where.", Fixed: true},
		{Code: 3, Label: "Its config does not read", Description: "The settings built into it do not read as a minion config: " +
			"the binary is damaged. Build it again."},
		{Code: 4, Label: "Built without core's keys", Description: "Its config has no payload keys, and BOB's minions speak core's crypto. Build it again."},
		{Code: 5, Label: "No connection it can use", Description: "None of its connections is one it speaks: an http connection of a " +
			"reverse kind, or a tcp one. Build it with one."},
	},
}

// pathPrefix is BOB's path prefix parameter, described for its kind:
// required, with no default, so each connection's path is one an operator
// chose (the form's Generate helper makes one), never one every build shares.
func pathPrefix(help string) protocol.FieldSpec {
	return protocol.FieldSpec{
		Key: "path_prefix", Num: 2, Type: protocol.FieldString, Format: protocol.FormatPath, Label: "Path prefix", Required: true,
		Group: "HTTP", Order: 2, Description: help,
		Pattern: `^/[A-Za-z0-9._~!$&'()*+,;=:@%/-]*$`, MaxLength: 256,
	}
}

// bob builds dummy minions, the way its management says (management.go).
type bob struct {
	// minionSrc is the minion module's directory, compiled for each target
	// (compiledTargets).
	minionSrc string
	settings  atomic.Pointer[settings]
}

// settings are BOB's own properties that shape its builds.
type settings struct {
	fail bool // fail_builds
}

// current is the settings a build starts with: the defaults until management
// applies any.
func (b *bob) current() settings {
	if s := b.settings.Load(); s != nil {
		return *s
	}
	return settings{}
}

// The steps of BOB's builds.
var (
	stepBadge   = protocol.BuildStep{ID: "badge", Label: "Check the badge"}
	stepCompile = protocol.BuildStep{ID: "compile", Label: "Compile the binary"}
	stepUpload  = protocol.BuildStep{ID: "upload", Label: "Upload the artifact"}
)

// Steps is the plan for a build of req: the badge is checked only when there
// is one.
func (b *bob) Steps(req protocol.BuildRequest) []protocol.BuildStep {
	var steps []protocol.BuildStep
	if id, _ := req.Values["badge"].(string); id != "" {
		steps = append(steps, stepBadge)
	}
	return append(steps, stepCompile, stepUpload)
}

func (b *bob) Build(ctx context.Context, job *factory.Job) (factory.Result, error) {
	s := b.current()
	var badgeSHA string
	if f, ok := job.File("badge"); ok {
		job.Step(stepBadge.ID, "checking the badge")
		job.Logf("badge %s: %d bytes, %s", f.Name, f.Size, cmp.Or(f.MediaType, "no media type"))
		if _, err := job.ReadFile(ctx, f); err != nil {
			job.Logf("the badge does not read: %v", err)
			return factory.Result{}, factory.Fail("badge_unreadable", err.Error())
		}
		badgeSHA = f.SHA256
		job.Logf("badge checked: its size and SHA-256 match")
	}
	req := job.Request
	job.Step(stepCompile.ID, "go build for "+req.Platform)
	if s.fail {
		job.Logf("fail_builds is on: BOB fails every build")
		return factory.Result{}, factory.Fail("knocked_out", "BOB is set to fail every build (fail_builds)")
	}
	if name, ok := factoryBased(req); ok {
		job.Logf("connection %s is a factory-based HTTP connection: BOB decides no addresses", name)
		return factory.Result{}, factory.Fail("factory_based_http",
			"connection "+name+": a factory-based HTTP connection leaves the addresses to the factory, and BOB decides none: give it a url-based endpoint")
	}
	// Core's minion config, checked with the request: baked in as it came,
	// the minion reads it by numbers alone.
	job.Logf("dummy minion of build %s for %s with %d connection(s), a %d-byte config", req.BuildID, req.Platform,
		len(req.Connections), len(req.MinionConfig))

	exits := exitCodes(req)
	if len(exits) > 0 {
		job.Logf("exit codes of its own: %s", formatExitCodes(exits))
	}
	out := &lineLog{logf: job.Logf, line: compileProgress(job, req.Platform)}
	bin, err := compile(ctx, b.minionSrc, req.Target, req.Platform, req.MinionConfig, exits, goarmOf(req), out)
	out.Flush()
	switch {
	case errors.Is(err, errNoToolchain):
		return factory.Result{}, factory.Fail("no_toolchain", err.Error())
	case err != nil && ctx.Err() == nil:
		return factory.Result{}, factory.Fail("compile_failed", "the dummy minion did not compile; see the build log")
	case err != nil:
		return factory.Result{}, err
	}
	job.Logf("compiled a %d-byte binary for %s", len(bin), req.Platform)

	a := artifactKinds[req.Target]
	name := "bob-" + req.BuildID[:8] + a.ext
	job.Step(stepUpload.ID, "uploading "+name)
	sum := sha256.Sum256(bin)
	job.Logf("uploading %s: %d bytes, %s, SHA-256 %x", name, len(bin), a.mediaType, sum)
	if err := job.UploadArtifact(ctx, name, a.mediaType, bytes.NewReader(bin)); err != nil {
		job.Logf("the upload failed: %v", err)
		return factory.Result{}, err
	}
	job.Logf("uploaded %s", name)

	mapName := "bob-" + req.BuildID[:8] + ".map"
	mapBytes, nfuncs, err := buildLinkMap(name, bin)
	if err != nil {
		job.Logf("linkage map failed: %v", err)
		return factory.Result{}, factory.Fail("link_map_failed", "could not extract linkage map")
	}
	if req.Sidecars != nil && req.Sidecars.UploadURL != "" {
		mapSum := sha256.Sum256(mapBytes)
		job.Step(stepUpload.ID, "uploading "+mapName)
		job.Logf("uploading sidecar %s (%s): %d bytes, %d functions, SHA-256 %x",
			linkMapSidecarKey, mapName, len(mapBytes), nfuncs, mapSum)
		if err := job.UploadSidecar(ctx, linkMapSidecarKey, mapName, linkMapMediaType, bytes.NewReader(mapBytes)); err != nil {
			job.Logf("the sidecar upload failed: %v", err)
			return factory.Result{}, err
		}
		job.Logf("uploaded sidecar %s (%s)", linkMapSidecarKey, mapName)
	}

	var traits []string
	if badgeSHA != "" {
		traits = append(traits, "badged")
	}
	invocation := "./" + name + " describe"
	if req.Target == "windows-exe" {
		invocation = `.\` + name + " describe"
	}
	var tokenBuf [16]byte
	_, _ = rand.Read(tokenBuf[:])
	metadata := map[string]any{
		"go_version":    runtime.Version(),
		"config_size":   len(req.MinionConfig),
		"command_count": len(req.Commands),
		"invocation":    invocation,
		"build_token":   hex.EncodeToString(tokenBuf[:]),
	}
	if badgeSHA != "" {
		metadata["badge_sha256"] = badgeSHA
	}
	if req.Platform == "linux/arm" {
		if goarm := goarmOf(req); goarm != "" {
			metadata["goarm"] = goarm
		} else {
			metadata["goarm"] = "7"
		}
	} else if goarm := goarmOf(req); goarm != "" {
		metadata["goarm"] = goarm
	}
	return factory.Result{
		Warnings: []string{"a dummy minion, made to try the build flow end to end"},
		Traits:   traits,
		Metadata: metadata,
	}, nil
}

// httpFactoryBased is the HTTP channel's mode (its connection schema's
// version 4) in which the factory decides a minion's addresses.
const httpFactoryBased = "factory-based"

// factoryBased is the name of the first of req's HTTP connections whose
// addresses the factory is to decide; false for none. BOB decides none: its
// minions connect to a connection's base URL and the additional ones.
func factoryBased(req protocol.BuildRequest) (string, bool) {
	for i, c := range req.Connections {
		if c.Endpoint.Channel.ModuleName == "http" && c.Endpoint.Params["mode"] == httpFactoryBased {
			return cmp.Or(c.Endpoint.Name, fmt.Sprintf("http-%d", i+1)), true
		}
	}
	return "", false
}

// compileProgress counts the packages go build -v names as it compiles them
// and says so on the compile step ("go build for linux/amd64: 12 packages
// compiled", only those not in the build cache):
// the step's message changes as the build goes, with its log.
func compileProgress(job *factory.Job, platform string) func(line string) {
	packages := 0
	return func(line string) {
		if isPackageLine(line) {
			packages++
			unit := "packages"
			if packages == 1 {
				unit = "package"
			}
			job.Step(stepCompile.ID, fmt.Sprintf("go build for %s: %d %s compiled", platform, packages, unit))
		}
	}
}

// isPackageLine reports whether a line of go build -v's output names a
// package it compiled: an import path alone, not the command line BOB logs
// ("$ ..."), a compiler error ("./x.go:3:1: ...") or a heading ("# pkg").
func isPackageLine(line string) bool {
	return line != "" && !strings.ContainsAny(line, " \t:") && !strings.HasPrefix(line, "$") && !strings.HasPrefix(line, "#")
}

// artifactKinds are what each target's artifact is named and typed as.
var artifactKinds = map[string]struct{ ext, mediaType string }{
	"linux-elf":   {".bin", "application/x-executable"},
	"windows-exe": {".exe", "application/vnd.microsoft.portable-executable"},
}

func smbCredentialParam(num, order int) protocol.FieldSpec {
	return protocol.FieldSpec{
		Key: protocol.ParamCredential, Num: num, Type: protocol.FieldCredential, Label: "Network share credential",
		Accept: []string{protocol.CredentialTypePlaintext, protocol.CredentialTypeHash, protocol.CredentialTypeTicket}, Order: order,
		Description: "Optional credential (plaintext, NT hash, or Kerberos ticket) for accessing an unmounted SMB share (\\\\host\\share\\...).",
	}
}
