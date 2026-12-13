// Native integration leaves provider authentication and model selection to the
// caller. Only the initial user input is eligible for local interception.
package adapters

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	bundled "github.com/Helms-AI/harness-router/adapters"
)

const wrappedHook = "HARNESS_ROUTER_WRAPPER_HOOK_ACTIVE"

func supportsNative(name string) bool {
	return name == "claude-code" || name == "codex" || name == "pi"
}

func unsupportedNative(name string) error {
	return fmt.Errorf("%s has no supported blocking native prompt hook; use harness-router native-turn --harness %s for individual prompts, or explicitly configure tier_first for gateway routing", name, name)
}

func hookCommand(exe, name string) string {
	// If the executable has disappeared or fails before it can return a
	// decision, a blocking exit is understood by both native hosts.
	if runtime.GOOS == "windows" {
		if name == "claude-code" {
			return "& '" + strings.ReplaceAll(exe, "'", "''") + "' native-hook --harness " + name + "; if (!$?) { exit 2 }"
		}
		// Codex may use cmd.exe or PowerShell. Invoke PowerShell explicitly.
		// Encode only the path so spaces, %, $, and quotes survive both shells.
		path := base64.StdEncoding.EncodeToString([]byte(exe))
		return `powershell.exe -NoLogo -NoProfile -NonInteractive -Command "try { & ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('` + path + `'))) native-hook --harness ` + name + `; if ((Get-Variable LASTEXITCODE -ValueOnly) -ne 0) { exit 2 } } catch { exit 2 }"`
	}
	return shQuote(exe) + " native-hook --harness " + name + " || exit 2"
}

// Completion hooks are observational. A missing executable or unavailable
// service must never turn a native Stop event into a request to continue.
func completionCommand(exe, name string) string {
	if runtime.GOOS != "windows" {
		return shQuote(exe) + " native-complete --harness " + name + " >/dev/null 2>&1; echo '{}'"
	}
	if name == "claude-code" {
		return "try { & '" + strings.ReplaceAll(exe, "'", "''") + "' native-complete --harness " + name + " | Out-Null } catch {} ; Write-Output '{}'; exit 0"
	}
	path := base64.StdEncoding.EncodeToString([]byte(exe))
	return `powershell.exe -NoLogo -NoProfile -NonInteractive -Command "try { & ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('` + path + `'))) native-complete --harness ` + name + ` | Out-Null } catch {} ; Write-Output '{}'; exit 0"`
}

func nativeRun(ctx context.Context, m Manifest, home string, args []string, out io.Writer) error {
	if !supportsNative(m.Name) {
		return unsupportedNative(m.Name)
	}
	bin, err := m.executable()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	env := append(os.Environ(), wrappedHook+"=1", wrappedHook+"_HARNESS="+m.Name, "HARNESS_ROUTER_WRAPPER_COMPLETIONS=1", "HARNESS_ROUTER_HOME="+home)
	var flags []string
	switch m.Name {
	case "claude-code":
		if conflictingFlags(args, "--file") {
			return errors.New("Claude prompt hooks do not report file attachments; use an attachment-aware integration with native-turn")
		}
		if os.Getenv("CLAUDE_CODE_SIMPLE") == "1" || conflictingFlags(args, "--bare", "--safe-mode", "--settings", "--remote", "--remote-control", "--teleport") {
			return errors.New("these Claude Code settings can disable the native routing hook; remove the conflicting option or use harness-router native-turn")
		}
		hook := map[string]any{"type": "command", "command": hookCommand(exe, m.Name), "timeout": 90, "onFailure": "block"}
		receipt := map[string]any{"type": "command", "command": completionCommand(exe, m.Name), "timeout": 3}
		if runtime.GOOS == "windows" {
			receipt["shell"] = "powershell"
			hook["shell"] = "powershell"
		}
		completed := []any{map[string]any{"hooks": []any{receipt}}}
		settings, err := json.Marshal(map[string]any{"hooks": map[string]any{"UserPromptSubmit": []any{map[string]any{"hooks": []any{hook}}}, "Stop": completed, "StopFailure": completed}})
		if err != nil {
			return err
		}
		flags = []string{"--settings", string(settings)}
	case "codex":
		if conflictingFlags(args, "--image", "-i") {
			return errors.New("Codex prompt hooks do not report image attachments; use an attachment-aware integration with native-turn")
		}
		if codexHookConflict(args) {
			return errors.New("these Codex options change hook trust, execution host, or session directory; start the wrapper in the target directory with native hooks enabled")
		}
		command := hookCommand(exe, m.Name)
		configFlag := "hooks.UserPromptSubmit=[{hooks=[{type=\"command\",command=" + strconv.Quote(command) + ",timeout=90}]}]"
		flags = []string{"-c", configFlag}
		receiptFlag := "=[{hooks=[{type=\"command\",command=" + strconv.Quote(completionCommand(exe, m.Name)) + ",timeout=3}]}]"
		for _, event := range []string{"Stop", "Interrupt"} {
			flags = append(flags, "-c", "hooks."+event+receiptFlag)
		}
		if !trustedCodexHook(ctx, bin, flags, command, env) {
			quote := shQuote
			if runtime.GOOS == "windows" {
				quote = func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
			}
			return fmt.Errorf("Codex has not confirmed its routing hook is enabled and trusted. To review, start codex -c %s, open /hooks, trust the Harness Router UserPromptSubmit command, and exit before sending prompts. Then retry harness-router run codex", quote(configFlag))
		}
	case "pi":
		dir, err := os.MkdirTemp("", "harness-router-pi-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		extension := filepath.Join(dir, "pi-native.mjs")
		body, err := bundled.Files.ReadFile("pi-native.mjs")
		if err != nil {
			return err
		}
		if err = os.WriteFile(extension, body, 0600); err != nil {
			return err
		}
		// Resolve /var symlinks on macOS just as Node does for import.meta.url.
		extension, err = filepath.EvalSymlinks(extension)
		if err != nil {
			return err
		}
		env = append(env, "HARNESS_ROUTER_NATIVE_EXECUTABLE="+exe, "HARNESS_ROUTER_PI_EXTENSION="+extension)
		flags = []string{"--extension", extension}
	}
	cmd := exec.CommandContext(ctx, bin, append(flags, args...)...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, out, os.Stderr
	return cmd.Run()
}

func codexHookConflict(args []string) bool {
	if conflictingFlags(args, "--dangerously-bypass-hook-trust", "--remote", "--cd", "-C") {
		return true
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "-C") && len(arg) > 2 {
			return true
		}
		flag, value, set := strings.Cut(arg, "=")
		if strings.HasPrefix(flag, "-c") && len(flag) > 2 {
			flag, value, set = "-c", arg[2:], true
		}
		if flag != "-c" && flag != "--config" && flag != "--disable" {
			continue
		}
		if !set && i+1 < len(args) {
			i++
			value = args[i]
		}
		if flag == "--disable" {
			if value == "hooks" || value == "codex_hooks" {
				return true
			}
			continue
		}
		key, _, _ := strings.Cut(value, "=")
		key = strings.Trim(strings.TrimSpace(key), "'\"")
		if key == "hooks" || strings.HasPrefix(key, "hooks.") || key == "features" || strings.HasSuffix(key, ".hooks") {
			return true
		}
	}
	return false
}

func conflictingFlags(args []string, flags ...string) bool {
	for _, arg := range args {
		key, _, _ := strings.Cut(arg, "=")
		for _, denied := range flags {
			if key == denied {
				return true
			}
		}
	}
	return false
}

// Codex trusts exact hook definitions. Query the native host, which merges all
// applicable layers, instead of inspecting or changing the user's config file.
func trustedCodexHook(ctx context.Context, bin string, flags []string, command string, env []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cwd, err := os.Getwd()
	if err != nil {
		return false
	}
	cmd := exec.CommandContext(ctx, bin, append(append([]string{}, flags...), "app-server")...)
	cmd.Env = env
	input, err := cmd.StdinPipe()
	if err != nil {
		return false
	}
	output, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return false
	}
	defer func() { input.Close(); cancel(); cmd.Wait() }()
	writer := json.NewEncoder(input)
	reader := json.NewDecoder(io.LimitReader(output, 4<<20))
	send := func(id int, method string, params any) error {
		return writer.Encode(map[string]any{"id": id, "method": method, "params": params})
	}
	receive := func(id int, dst any) bool {
		for {
			var reply struct {
				ID     int
				Result json.RawMessage
			}
			if reader.Decode(&reply) != nil {
				return false
			}
			if reply.ID == id {
				return json.Unmarshal(reply.Result, dst) == nil
			}
		}
	}
	var initResult map[string]any
	if send(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "harness_router", "title": "Harness Router", "version": "1"}, "capabilities": map[string]bool{"experimentalApi": true}}) != nil || !receive(1, &initResult) {
		return false
	}
	if writer.Encode(map[string]any{"method": "initialized", "params": map[string]any{}}) != nil || send(2, "hooks/list", map[string][]string{"cwds": {cwd}}) != nil {
		return false
	}
	var hooks struct {
		Data []struct {
			Errors []json.RawMessage
			Hooks  []struct {
				Source, EventName, HandlerType, Command, TrustStatus string
				Enabled                                              bool
			}
		}
	}
	if !receive(2, &hooks) || len(hooks.Data) != 1 || len(hooks.Data[0].Errors) != 0 {
		return false
	}
	for _, h := range hooks.Data[0].Hooks {
		if h.Source == "sessionFlags" && h.EventName == "userPromptSubmit" && h.HandlerType == "command" && h.Command == command && h.Enabled && h.TrustStatus == "trusted" {
			return true
		}
	}
	return false
}
