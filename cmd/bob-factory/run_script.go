package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/logoscore/logos-golang-factory-core/pkg/factory"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

const maxRunScriptBytes = 256 << 10

type runScriptCtx struct {
	Interpreter string `json:"interpreter"`
	Program     string `json:"program"`
	SourceName  string `json:"source_name,omitempty"`
}

var ansiCSI = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

var (
	preprocessors = map[string]factory.Preprocessor{
		"run_script":    factory.PreprocessorFunc(preprocessRunScript),
		"mass_download": factory.PreprocessorFunc(preprocessMassDownload),
		"shell":         factory.PreprocessorFunc(preprocessShell),
	}
	postprocessors = map[string]factory.Postprocessor{
		"run_script":    factory.PostprocessorFunc(postprocessRunScript),
		"shell":         factory.PostprocessorFunc(postprocessShell),
		"ls":            factory.PostprocessorFunc(postprocessFileCommand),
		"download":      factory.PostprocessorFunc(postprocessFileCommand),
		"upload":        factory.PostprocessorFunc(postprocessFileCommand),
		"stream_upload": factory.PostprocessorFunc(postprocessFileCommand),
		"rm":            factory.PostprocessorFunc(postprocessFileCommand),
		"ifaces":        factory.PostprocessorFunc(postprocessIfaces),
		"routes":        factory.PostprocessorFunc(postprocessRoutes),
		"logons":        factory.PostprocessorFunc(postprocessLogons),
	}
)

func preprocessRunScript(ctx context.Context, call factory.PreprocessCall) (factory.PreprocessResult, error) {
	file, hasFile := call.File("script")
	source, _ := protocol.ArgString(call.Args, "source")

	if !hasFile && strings.TrimSpace(source) == "" {
		return factory.PreprocessResult{}, errors.New("give either a script file or inline source")
	}
	if hasFile && strings.TrimSpace(source) != "" {
		return factory.PreprocessResult{}, errors.New("give either a script file or inline source, not both")
	}

	var body string
	var sourceName string
	if hasFile {
		raw, err := call.ReadFile(ctx, file)
		if err != nil {
			return factory.PreprocessResult{}, fmt.Errorf("download script file: %w", err)
		}
		if len(raw) == 0 {
			return factory.PreprocessResult{}, errors.New("script file is empty")
		}
		if len(raw) > maxRunScriptBytes {
			return factory.PreprocessResult{}, fmt.Errorf("script file is %d bytes, max is %d", len(raw), maxRunScriptBytes)
		}
		body = string(raw)
		sourceName = file.Name
	} else {
		if len(source) > maxRunScriptBytes {
			return factory.PreprocessResult{}, fmt.Errorf("source is %d bytes, max is %d", len(source), maxRunScriptBytes)
		}
		body = source
	}

	interp, _ := protocol.ArgString(call.Args, "interpreter")
	if interp == "" || interp == "auto" {
		interp = detectInterpreter(body, sourceName, call.OS)
	}

	argsStr, _ := protocol.ArgString(call.Args, "args")
	scriptArgs, err := splitShellArgs(argsStr)
	if err != nil {
		return factory.PreprocessResult{}, fmt.Errorf("args: %w", err)
	}

	program, argv, stdin, err := buildScriptInvocation(interp, call.OS, scriptArgs, body)
	if err != nil {
		return factory.PreprocessResult{}, err
	}

	timeout, _ := protocol.ArgString(call.Args, "timeout")
	if timeout == "" {
		timeout = "30s"
	}

	wireArgs := map[string]any{
		"program": program,
		"stdin":   stdin,
		"timeout": timeout,
	}
	if len(argv) > 0 {
		wireArgs["argv"] = argv
	}
	return factory.PreprocessResult{Args: wireArgs}.WithCtx(runScriptCtx{
		Interpreter: interp,
		Program:     program,
		SourceName:  sourceName,
	}), nil
}

func postprocessRunScript(ctx context.Context, call factory.PostprocessCall) (factory.PostprocessResult, error) {
	var meta runScriptCtx
	_ = call.ReadCtx(&meta)

	rawOut, err := call.Out(ctx)
	if err != nil {
		return factory.PostprocessResult{}, fmt.Errorf("read output: %w", err)
	}

	normalized := normalizeScriptOut(rawOut)
	trimmed := bytes.TrimSpace(normalized)

	res := factory.PostprocessPass(call.Result)
	if !bytes.Equal(normalized, rawOut) {
		res = res.WithOut(normalized)
	}
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
		res = res.WithData(json.RawMessage(trimmed))
	}

	if call.Result.Exit != nil && *call.Result.Exit != 0 && res.Err == "" && len(trimmed) == 0 {
		prog := meta.Program
		if prog == "" {
			prog = "script"
		}
		var msg string
		if *call.Result.Exit == 127 {
			msg = fmt.Sprintf("%s exited with status 127 (command not found)", prog)
		} else {
			msg = fmt.Sprintf("%s exited with status %d", prog, *call.Result.Exit)
		}
		res = factory.PostprocessFail(msg).WithExit(*call.Result.Exit)
	}

	if machineEnrichmentRequested(call) {
		enrichMachineOutput(ctx, call, normalized, true)
	}
	return res, nil
}

func detectInterpreter(body, filename, targetOS string) string {
	if first, _, _ := strings.Cut(body, "\n"); strings.HasPrefix(first, "#!") {
		line := strings.ToLower(strings.TrimSpace(first[2:]))
		switch {
		case strings.Contains(line, "python"):
			return "python3"
		case strings.Contains(line, "bash"):
			return "bash"
		case strings.Contains(line, "pwsh") || strings.Contains(line, "powershell"):
			return "powershell"
		case strings.Contains(line, "sh"):
			return "sh"
		}
	}
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".py":
		return "python3"
	case ".bash":
		return "bash"
	case ".sh":
		return "sh"
	case ".ps1":
		return "powershell"
	case ".bat", ".cmd":
		return "cmd"
	}
	if strings.EqualFold(targetOS, "windows") {
		return "powershell"
	}
	return "sh"
}

func buildScriptInvocation(interp, targetOS string, args []string, body string) (program string, argv []string, stdin string, err error) {
	isWin := strings.EqualFold(targetOS, "windows")
	switch interp {
	case "sh":
		if isWin {
			return "", nil, "", errors.New("sh interpreter is not supported on Windows")
		}
		return "/bin/sh", append([]string{"-s", "--"}, args...), body, nil
	case "bash":
		if isWin {
			return "", nil, "", errors.New("bash interpreter is not supported on Windows")
		}
		return "bash", append([]string{"-s", "--"}, args...), body, nil
	case "python3":
		prog := "python3"
		if isWin {
			prog = "python"
		}
		return prog, append([]string{"-"}, args...), body, nil
	case "powershell":
		prog := "pwsh"
		if isWin {
			prog = "powershell.exe"
		}
		if len(args) > 0 {
			return "", nil, "", errors.New("powershell stdin mode does not accept positional args")
		}
		return prog, []string{"-NoProfile", "-Command", "-"}, body, nil
	case "cmd":
		if !isWin {
			return "", nil, "", errors.New("cmd interpreter is only supported on Windows")
		}
		if len(args) > 0 {
			return "", nil, "", errors.New("cmd stdin mode does not accept positional args")
		}
		return "cmd.exe", []string{"/Q", "/K"}, body + "\r\nexit\r\n", nil
	default:
		return "", nil, "", fmt.Errorf("unknown interpreter %q", interp)
	}
}

func normalizeScriptOut(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	out := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	if bytes.IndexByte(out, 0x1b) >= 0 {
		out = ansiCSI.ReplaceAll(out, nil)
	}
	return out
}

// splitShellArgs splits a simple argument string honoring single and double
// quotes and backslash escapes.
func splitShellArgs(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	var quote rune
	escaped := false
	inToken := false

	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
			inToken = true
		case r == '\\' && quote != '\'':
			escaped = true
			inToken = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case r == ' ' || r == '\t' || r == '\n':
			if inToken {
				out = append(out, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if escaped {
		return nil, errors.New("trailing backslash")
	}
	if quote != 0 {
		return nil, errors.New("unclosed quote")
	}
	if inToken {
		out = append(out, cur.String())
	}
	return out, nil
}
