package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Helms-AI/harness-router/internal/operation"
)

// Pin the independently packaged CLI and its dependency-free runtime. A global operator
// binding can select a newer approved installation without changing the router binary.
const (
	BundledBusVersion = "0.5.0"
	BundledBusHash    = "a3fb405ca15c9100cd81bd89e34569cf8fe982560107df3c4f0b3b4effac265f"
)

var (
	busRoomName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,79}$`)
	busGroupID  = regexp.MustCompile(`^fan_[a-f0-9]{32}$`)
	busTarget   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,95}$`)
	busCode     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,60}$`)
	busID       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
)

// BusBinding configures a verified Agent Bus installation for fanout share.
type BusBinding struct {
	PluginRoot        string `json:"plugin_root"`
	SHA256            string `json:"sha256"`
	Node              string `json:"node,omitempty"`
	PassSlackBotToken bool   `json:"pass_slack_bot_token,omitempty"`
}

// ShareReceipt is returned after posting a fan-out completion summary to Agent Bus.
type ShareReceipt struct {
	Status          string `json:"status"`
	Group           string `json:"group"`
	Room            string `json:"room"`
	SubmissionID    string `json:"submission_id"`
	EnvelopeID      string `json:"envelope_id"`
	ConfirmedRoutes int    `json:"confirmed_routes"`
}

// FanoutResultsCall fetches fan-out results from the router daemon.
type FanoutResultsCall func(context.Context, string, map[string]any) (json.RawMessage, error)

// ShareFanout validates a fanout share request and posts only target/status
// summaries to the named Agent Bus room.
func ShareFanout(ctx context.Context, home, cwd string, raw json.RawMessage, call FanoutResultsCall) (ShareReceipt, error) {
	var out ShareReceipt
	var args struct {
		ID   string `json:"id"`
		Room string `json:"room"`
	}
	if err := operation.Decode(raw, &args); err != nil {
		return out, err
	}
	if !busRoomName.MatchString(args.Room) || !busGroupID.MatchString(args.ID) {
		return out, errors.New("fanout share requires a group ID and an explicit room name")
	}
	physical, err := filepath.EvalSymlinks(cwd)
	if err != nil || !filepath.IsAbs(cwd) || cwd != physical {
		return out, errors.New("could not verify the physical workspace")
	}
	before, err := os.Stat(cwd)
	if err != nil || !before.IsDir() {
		return out, errors.New("workspace unavailable")
	}

	result, err := call(ctx, "results", map[string]any{"id": args.ID})
	if err != nil {
		return out, err
	}
	// Decode just the status projection. Answers, errors, prompts, native IDs, paths and
	// artifacts have no field here and cannot be serialized into the Agent Bus envelope.
	var reply struct {
		Done  bool `json:"done"`
		Group struct {
			ID       string                            `json:"id"`
			Status   string                            `json:"status"`
			Children []struct{ Target, Status string } `json:"children"`
		} `json:"group"`
	}
	if err = json.Unmarshal(result, &reply); err != nil || reply.Group.ID != args.ID {
		return out, errors.New("fan-out result unavailable in this workspace")
	}
	group := reply.Group
	if !reply.Done || (group.Status != "complete" && group.Status != "partial") || len(group.Children) < 1 || len(group.Children) > 8 {
		return out, errors.New("the group must finish before sharing a completion summary")
	}
	slices.SortStableFunc(group.Children, func(a, b struct{ Target, Status string }) int { return strings.Compare(a.Target, b.Target) })
	lines := []string{"Fan-out " + group.Status + "."}
	for _, child := range group.Children {
		if !busTarget.MatchString(child.Target) || !slices.Contains([]string{"completed", "failed", "canceled", "interrupted"}, child.Status) {
			return out, errors.New("invalid target or terminal status in the fan-out result")
		}
		lines = append(lines, child.Target+" "+child.Status)
	}
	body := strings.Join(lines, "\n")
	key := sha256.Sum256([]byte(args.ID + "\x00" + args.Room + "\x00" + body))
	out = ShareReceipt{Group: args.ID, Room: args.Room, SubmissionID: "fanout-" + hex.EncodeToString(key[:])}

	node, entry, env, cleanup, err := busRuntime(home, cwd)
	if err != nil {
		return out, err
	}
	defer cleanup()
	now, err := os.Stat(cwd)
	if err != nil || !os.SameFile(before, now) {
		return out, errors.New("workspace changed during the share request")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, entry, "--json", "send", "--room", args.Room, "--thread", args.ID, "--submission-id", out.SubmissionID,
		"--", args.Room, "PROGRESS", "Fan-out "+args.ID, body)
	cmd.Dir, cmd.Env, cmd.WaitDelay = cwd, env, time.Second
	var output busOutput
	cmd.Stdout = &output
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	var message struct {
		Code       string                        `json:"code"`
		Submission string                        `json:"submission_id"`
		Envelope   struct{ ID, Room, To string } `json:"envelope"`
		Delivered  []json.RawMessage             `json:"delivered"`
	}
	if json.Unmarshal(output.Bytes(), &message) != nil {
		return out, errors.New("Agent Bus did not return a delivery receipt")
	}
	if runErr != nil {
		var exit *exec.ExitError
		if !errors.As(runErr, &exit) || exit.ExitCode() != 4 {
			if busCode.MatchString(message.Code) {
				return out, fmt.Errorf("Agent Bus refused the share (%s)", message.Code)
			}
			return out, errors.New("Agent Bus refused the share")
		}
		out.Status = "partial"
	} else {
		out.Status = "delivered"
	}
	if !busID.MatchString(message.Envelope.ID) || message.Submission != out.SubmissionID || message.Envelope.Room != args.Room || message.Envelope.To != args.Room || len(message.Delivered) == 0 {
		return out, errors.New("Agent Bus returned an invalid room delivery receipt")
	}
	out.EnvelopeID, out.ConfirmedRoutes = message.Envelope.ID, len(message.Delivered)
	return out, nil
}

// Limit provider-controlled output and never echo it into the caller's terminal or MCP.
type busOutput struct{ data bytes.Buffer }

func (b *busOutput) Bytes() []byte { return b.data.Bytes() }

func (b *busOutput) Write(p []byte) (int, error) {
	if len(p) > (256<<10)-b.data.Len() {
		return 0, errors.New("Agent Bus receipt exceeds its size limit")
	}
	return b.data.Write(p)
}

func busRuntime(home, cwd string) (node, entry string, env []string, cleanup func(), err error) {
	var cfg BusBinding
	raw, e := os.ReadFile(filepath.Join(home, "agent-bus-share.json"))
	var roots []string
	switch {
	case e == nil:
		if operation.Decode(raw, &cfg) != nil || !filepath.IsAbs(cfg.PluginRoot) || len(cfg.SHA256) != 64 {
			return "", "", nil, nil, errors.New("agent-bus-share.json requires an absolute plugin_root and its SHA-256")
		}
		if _, e = hex.DecodeString(cfg.SHA256); e != nil {
			return "", "", nil, nil, errors.New("invalid Agent Bus SHA-256")
		}
		roots = []string{cfg.PluginRoot}
	case errors.Is(e, os.ErrNotExist):
		cfg.SHA256 = BundledBusHash
		userHome, e := os.UserHomeDir()
		if e != nil {
			return "", "", nil, nil, e
		}
		for _, host := range []struct{ env, name string }{{"CODEX_HOME", ".codex"}, {"CLAUDE_CONFIG_DIR", ".claude"}} {
			p := os.Getenv(host.env)
			if p == "" {
				p = filepath.Join(userHome, host.name)
			}
			if !filepath.IsAbs(p) {
				continue
			}
			cache := filepath.Join(p, "plugins", "cache")
			markets, e := os.ReadDir(cache)
			if e != nil {
				continue
			}
			for _, market := range markets {
				roots = append(roots, filepath.Join(cache, market.Name(), "agent-bus", BundledBusVersion))
			}
		}
	default:
		return "", "", nil, nil, errors.New("could not read the global Agent Bus binding")
	}
	node, err = busNode(cfg.Node, cwd)
	if err != nil {
		return
	}
	var files map[string][]byte
	for _, candidate := range roots {
		if files = verifiedBusFiles(candidate, cfg.SHA256); files != nil {
			break
		}
	}
	if files == nil {
		err = errors.New("install the matching Agent Bus plugin or configure a verified plugin_root in agent-bus-share.json")
		return
	}
	// Execute the bytes already verified, even if a marketplace update replaces the
	// installed package between verification and process startup.
	dir, e := os.MkdirTemp("", "harness-router-agent-bus-")
	if e != nil {
		err = e
		return
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	files["package.json"] = []byte(`{"type":"module"}`)
	for name, data := range files {
		f := filepath.Join(dir, filepath.FromSlash(name))
		if e = os.MkdirAll(filepath.Dir(f), 0700); e == nil {
			e = os.WriteFile(f, data, 0600)
		}
		if e != nil {
			cleanup()
			err = errors.New("could not prepare the verified Agent Bus CLI")
			return
		}
	}
	return node, filepath.Join(dir, "scripts", "agent-bus"), BusEnvironment(cfg.PassSlackBotToken), cleanup, nil
}

func verifiedBusFiles(root, want string) map[string][]byte {
	actual, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil
	}
	names := []string{"scripts/agent-bus"}
	err = filepath.WalkDir(filepath.Join(actual, "lib"), func(f string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("unexpected symlink")
		}
		if !d.IsDir() && filepath.Ext(f) == ".mjs" {
			name, e := filepath.Rel(actual, f)
			if e != nil {
				return e
			}
			names = append(names, filepath.ToSlash(name))
		}
		if len(names) > 512 {
			return errors.New("too many runtime modules")
		}
		return nil
	})
	if err != nil {
		return nil
	}
	slices.Sort(names)
	sum := sha256.New()
	files := make(map[string][]byte, len(names))
	remaining := int64(4 << 20)
	for _, name := range names {
		f := filepath.Join(actual, filepath.FromSlash(name))
		physical, e := filepath.EvalSymlinks(f)
		if e != nil || physical != f {
			return nil
		}
		info, e := os.Stat(physical)
		if e != nil || !info.Mode().IsRegular() || info.Size() > remaining {
			return nil
		}
		source, e := os.Open(physical)
		if e != nil {
			return nil
		}
		data, e := io.ReadAll(io.LimitReader(source, remaining+1))
		source.Close()
		remaining -= int64(len(data))
		if e != nil || remaining < 0 {
			return nil
		}
		sum.Write([]byte(name))
		sum.Write([]byte{0})
		sum.Write(data)
		sum.Write([]byte{0})
		files[name] = data
	}
	if !strings.EqualFold(hex.EncodeToString(sum.Sum(nil)), want) {
		return nil
	}
	return files
}

func busNode(configured, cwd string) (string, error) {
	var choices []string
	if configured != "" {
		choices = []string{configured}
	} else {
		name := "node"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if filepath.IsAbs(dir) {
				choices = append(choices, filepath.Join(dir, name))
			}
		}
	}
	for _, candidate := range choices {
		if !filepath.IsAbs(candidate) {
			continue
		}
		actual, e := filepath.EvalSymlinks(candidate)
		if e != nil {
			continue
		}
		rel, e := filepath.Rel(cwd, actual)
		if e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		st, e := os.Stat(actual)
		if e == nil && st.Mode().IsRegular() && (runtime.GOOS == "windows" || st.Mode().Perm()&0111 != 0) {
			return actual, nil
		}
	}
	return "", errors.New("a trusted Node.js executable outside the workspace is required for Agent Bus")
}

// BusEnvironment returns the filtered environment variables passed to Agent Bus.
func BusEnvironment(slack bool) []string {
	keys := []string{"HOME", "USERPROFILE", "SystemRoot", "TMPDIR", "TEMP", "TMP", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
		"AGENT_BUS_AGENT", "AGENT_BUS_CONFIG", "AGENT_BUS_ROOT", "AGENT_BUS_PROJECT_SCOPE", "AGENT_BUS_NO_PROJECT_CONFIG"}
	if slack {
		keys = append(keys, "SLACK_BOT_TOKEN")
	}
	env := []string{}
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}
