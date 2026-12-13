package ingress

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/harnesses"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/router"
	"github.com/Helms-AI/harness-router/internal/sessions"
)

var startNative = regexp.MustCompile(`(?i)^(?:please\s+)?(?:start|open|launch|create)\s+(?:(?:a|an|new)\s+){0,2}([a-z][a-z0-9 -]{0,70}?)\s+(?:native\s+)?session[.!]?$`)
var startNativeWith = regexp.MustCompile(`(?i)^(?:please\s+)?(?:start|open|launch|create)\s+(?:(?:a|an|new|native)\s+){0,3}session\s+(?:with|in|using)\s+([a-z][a-z0-9 -]{0,70}?)[.!]?$`)
var useNative = regexp.MustCompile(`(?is)^(?:please\s+)?(?:use|ask)\s+([a-z0-9 ,&-]{1,180}?)\s+to\s+(.+)$`)
var groupNative = regexp.MustCompile(`(?is)^(?:please\s+)?(?:fan[- ]?out(?:\s+(?:(?:this|the)\s+)?prompt)?\s+(?:to|across)|(?:send|run)\s+(?:(?:this|the)\s+)?prompt\s+(?:to|through|across))\s+([a-z0-9 ,&-]{1,180}?)\s*:\s*(.+)$`)
var automaticNative = regexp.MustCompile(`(?is)^(?:please\s+)?(?:choose|pick|use)\s+(?:(?:the|a)\s+)?(?:best|most suitable)\s+(?:native\s+)?harness\s+(?:to|for)\s+(.+)$`)
var splitTargets = regexp.MustCompile(`(?i)\s*,\s*(?:and\s+)?|\s+and\s+|\s*&\s*`)
var promptPrefix = regexp.MustCompile(`(?is)^(?:(?:execute|run|answer|review)\s+(?:(?:this|the following|the)\s+)?prompt\s*:\s*)`)
var profileAlias = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func aliasName(value string) string {
	v := strings.ToLower(strings.Join(strings.Fields(value), " "))
	switch v {
	case "claude code", "claude-code":
		return "claude"
	case "google gemini neon", "gemini neon", "antigravity neon":
		return "gemini-neon"
	case "openai codex":
		return "codex"
	}
	return strings.ReplaceAll(v, " ", "-")
}

func parseIntent(text string) (op string, targets []string, prompt string) {
	s := strings.TrimSpace(text)
	for _, re := range []*regexp.Regexp{startNativeWith, startNative} {
		if m := re.FindStringSubmatch(s); m != nil {
			return "start", []string{aliasName(m[1])}, ""
		}
	}
	if m := automaticNative.FindStringSubmatch(s); m != nil {
		return "choose", nil, strings.TrimSpace(m[1])
	}
	m := useNative.FindStringSubmatch(s)
	if m == nil {
		m = groupNative.FindStringSubmatch(s)
	}
	if m == nil {
		return "", nil, ""
	}
	invalid := false
	for _, name := range splitTargets.Split(m[1], -1) {
		n := aliasName(name)
		if !profileAlias.MatchString(n) {
			return "", nil, ""
		}
		if slices.Contains(targets, n) {
			invalid = true
		}
		targets = append(targets, n)
	}
	prompt = strings.TrimSpace(promptPrefix.ReplaceAllString(m[2], ""))
	if invalid || len(targets) > 8 || prompt == "" {
		return "invalid", targets, prompt
	}
	return "fanout", targets, prompt
}

var nativeDriverCapabilities = map[string]string{
	"claude":      "Claude Code supports repository exploration, code review, file changes and tools.",
	"codex":       "OpenAI Codex supports working on a codebase, implementing changes, running checks and inspecting diffs.",
	"antigravity": "Google Antigravity supports native Gemini coding sessions, repository reasoning and tool-assisted work.",
}

var errChooseHarness = errors.New("Name the native harness to use. The decision model could not select one confidently.")

// Registry aliases and the harness name reported by a child hook may differ.
// Apply the same exact-workspace policy to both before a native handoff.
func (s *Server) authorizeProfile(ctx context.Context, cwd, target string, profile harnesses.Profile, text string) error {
	if err := s.authorizeNative(ctx, cwd, target, text); err != nil {
		return err
	}
	var native string
	switch profile.Kind {
	case "claude":
		native = "claude-code"
	case "antigravity":
		native = "antigravity"
	default:
		native = profile.Kind
	}
	if native != "" && native != target {
		return s.authorizeNative(ctx, cwd, native, text)
	}
	return nil
}

// The caller, candidate targets and the text actually sent are screened independently.
// Name, model, executable, credential profile and workspace path stay out of the wire request.
func (s *Server) chooseHarness(ctx context.Context, c *config.Config, cwd, caller, prompt string, profiles map[string]harnesses.Profile) (string, error) {
	if err := s.authorizeNative(ctx, cwd, caller, prompt); err != nil {
		return "", err
	}
	var ids []string
	for id, p := range profiles {
		if nativeDriverCapabilities[p.Kind] != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	options := make([]egress.NativeOption, 0, len(ids))
	localOnly := false
	for _, id := range ids {
		p := profiles[id]
		if s.authorizeProfile(ctx, cwd, id, p, prompt) != nil {
			localOnly = true
			continue
		}
		desc := nativeDriverCapabilities[p.Kind]
		if p.Description != "" {
			desc += " " + p.Description
			if s.authorizeNative(ctx, cwd, caller, p.Description) != nil || s.authorizeNative(ctx, cwd, caller, desc) != nil ||
				s.authorizeProfile(ctx, cwd, id, p, p.Description) != nil || s.authorizeProfile(ctx, cwd, id, p, desc) != nil {
				localOnly = true
			}
		}
		options = append(options, egress.NativeOption{ID: id, Description: desc})
	}
	if len(options) == 0 {
		return "", errChooseHarness
	}
	var voters []config.Model
	for _, id := range c.Decision {
		if m := c.Models[id]; m.DecisionOnly() && (!localOnly || m.Local) {
			voters = append(voters, m)
		}
	}
	deadline := time.Now().Add(time.Duration(c.DecisionTimeout) * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	for i, m := range voters {
		left := time.Until(deadline)
		if left <= 0 || ctx.Err() != nil {
			break
		}
		call, stop := context.WithTimeout(ctx, left/time.Duration(len(voters)-i))
		if !m.Local {
			s.Engine.RemoteDecisions.Add(1)
		}
		scores, err := s.Client.ScoreNativeHarnesses(call, m, options, prompt, localOnly)
		expired := call.Err() != nil
		stop()
		if err != nil || expired {
			continue
		}
		best, second := -1., -1.
		winner := ""
		for _, candidate := range options {
			p := scores.Matches[candidate.ID] // The System One parser validates one probability per key.
			if p > best {
				second, best, winner = best, p, candidate.ID
			} else if p > second {
				second = p
			}
		}
		if best > .5 && best >= c.Confidence && best > second && best-second >= c.WorkTypeMargin {
			return winner, nil
		}
	}
	return "", errChooseHarness
}

func (s *Server) handleNativeIntent(w http.ResponseWriter, r *http.Request, t NativeTurn, req *ir.Request, c *config.Config, cwd string) bool {
	op, targets, prompt := parseIntent(t.Prompt)
	if op == "" {
		return false
	}
	block := func(msg string) bool {
		reply(w, 200, NativeResult{Version: 1, Action: router.Block, Text: msg})
		return true
	}
	h, err := s.nativeInventory()
	if err != nil {
		return block("Native session service unavailable.")
	}
	profiles, err := h.Profiles(cwd, "workspace")
	if err != nil {
		return block("Native harness profiles could not be loaded.")
	}
	if op != "choose" {
		// A named configured harness distinguishes an explicit native submission
		// from ordinary prompts such as "use a map to index the entries".
		known := false
		for _, target := range targets {
			if _, ok := profiles.Profiles[target]; ok {
				known = true
			}
		}
		if !known {
			raw := strings.ToLower(strings.TrimSpace(t.Prompt))
			explicit := (op == "start" && strings.Contains(raw, "native session")) || (groupNative.MatchString(raw) && strings.HasPrefix(strings.TrimPrefix(raw, "please "), "fan"))
			if m := useNative.FindStringSubmatch(t.Prompt); m != nil {
				head := strings.Fields(strings.ToLower(m[1]))
				named := len(head) > 0 && !slices.Contains([]string{"a", "an", "the", "this", "our", "your"}, head[0])
				explicit = explicit || named && promptPrefix.MatchString(m[2])
			}
			if !explicit {
				return false
			}
			if op == "start" {
				return block(fmt.Sprintf("Unknown native harness %s. Use harness-router harness list to see this workspace’s profiles.", targets[0]))
			}
		}
	}
	if op == "invalid" {
		return block("Name up to eight distinct native harnesses and include the prompt to send.")
	}
	if len(prompt) > sessions.MaxPromptBytes {
		return block("The native prompt exceeds the session input limit.")
	}
	if d := router.PreviewRules(c, req); d.Private || d.Destination == router.Block {
		return block("Workspace privacy rules keep this request local.")
	}
	if prompt != "" && s.authorizeNative(r.Context(), cwd, t.Harness, prompt) != nil {
		return block("Workspace privacy rules keep this request local.")
	}
	if op == "choose" {
		id, err := s.chooseHarness(r.Context(), c, cwd, t.Harness, prompt, profiles.Profiles)
		if err != nil {
			return block(err.Error())
		}
		op, targets = "fanout", []string{id}
	}
	for _, target := range targets {
		if profile, ok := profiles.Profiles[target]; ok && s.authorizeProfile(r.Context(), cwd, target, profile, prompt) != nil {
			return block("Workspace privacy rules keep this request local.")
		}
	}
	m, err := s.sessionManager()
	if err != nil {
		return block("Could not start the native session supervisor.")
	}
	key := ""
	if t.RequestID != "" {
		key = traceKey("native-intent", t.Harness, t.RequestID, cwd)
	}
	request := sessions.Request{Op: op, Prompt: prompt, Mode: "read-only", Key: key}
	if op == "start" {
		request.Target = targets[0]
	} else {
		request.Targets = targets
	}
	got, err := m.Do(r.Context(), cwd, request)
	if err != nil {
		return block(err.Error())
	}
	if ss := got.Session; ss != nil {
		reply(w, 200, NativeResult{Version: 1, Action: router.Local, Text: fmt.Sprintf("%s native session %s (%s). Attach with harness-router session attach %s --interactive.", ss.Target, ss.ID, ss.Status, ss.ID)})
		return true
	}
	if got.Group == nil {
		return block("Native session returned no receipt.")
	}
	g := got.Group
	// Disconnecting this observer leaves the independently owned group running.
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	var cursor uint64
	for !got.Done && ctx.Err() == nil {
		got, err = m.Do(ctx, cwd, sessions.Request{Op: "events", ID: g.ID, After: cursor, WaitMS: 1500, Limit: 100})
		if err != nil {
			break
		}
		cursor = got.Next
		if got.Gap && len(got.Events) == 0 || slices.ContainsFunc(got.Events, func(e sessions.Event) bool { return e.Type == "approval" }) {
			break
		}
	}
	if got, err = m.Do(r.Context(), cwd, sessions.Request{Op: "results", ID: g.ID}); err == nil && got.Group != nil {
		g = got.Group
	}
	reply(w, 200, NativeResult{Version: 1, Action: router.Local, Text: nativeGroupText(g)})
	return true
}

func utf8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

const chatGroupLimit = 16 << 10

func nativeGroupText(g *sessions.Group) string {
	var header, body strings.Builder
	fmt.Fprintf(&header, "Native group %s (%s)", g.ID, g.Status)
	follow := fmt.Sprintf("\n\nRead full results with harness-router fanout results %s. Follow the trace with harness-router fanout watch %s.", g.ID, g.ID)
	room := chatGroupLimit - header.Len() - len(follow)
	for _, child := range g.Children {
		room -= len(fmt.Sprintf("\n\n%s · %s [session %s, turn %s]\n", child.Target, child.Status, child.SessionID, child.ID))
	}
	perChild := max(0, room/max(1, len(g.Children)))
	for _, child := range g.Children {
		fmt.Fprintf(&body, "\n\n%s · %s [session %s, turn %s]\n", child.Target, child.Status, child.SessionID, child.ID)
		out := child.Error
		if child.OutputAvailable {
			out = child.Final
		} else if child.Status == "completed" && out == "" {
			out = "The final answer is unavailable under this workspace’s replay settings."
		}
		if !utf8.ValidString(out) {
			out = strings.ToValidUTF8(out, "�")
		}
		if len(out) > perChild {
			const mark = " …"
			out = utf8Prefix(out, max(0, perChild-len(mark))) + mark
		}
		body.WriteString(out)
	}
	return header.String() + body.String() + follow
}
