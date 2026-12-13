package ingress

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Helms-AI/harness-router/internal/sessions"
)

type synthesisAnswer struct {
	Harness string `json:"harness"`
	TurnID  string `json:"turn_id"`
	Answer  string `json:"answer"`
	Excerpt bool   `json:"excerpt"`
}

type synthesisInput struct {
	Instructions      string            `json:"operator_instructions"`
	SourceGroup       string            `json:"source_group"`
	ExpectedResponses int               `json:"expected_responses"`
	SourceUsage       string            `json:"source_usage"`
	Answers           []synthesisAnswer `json:"completed_answers"`
}

// Encode once when inputs fit. For large results, retain an equal maximum prefix
// per available answer, including JSON escaping, label overhead and UTF-8 boundaries.
func boundedSynthesis(in synthesisInput) (string, error) {
	encode := func(n int) string {
		copy := in
		copy.Answers = make([]synthesisAnswer, len(in.Answers))
		for i, a := range in.Answers {
			a.Excerpt = len(a.Answer) > n
			if a.Excerpt {
				a.Answer = utf8Prefix(a.Answer, n)
			}
			copy.Answers[i] = a
		}
		b, _ := json.Marshal(copy)
		return string(b)
	}
	out := encode(sessions.MaxPromptBytes)
	if len(out) <= sessions.MaxPromptBytes {
		return out, nil
	}
	lo, hi := 1, sessions.MaxPromptBytes
	for _, a := range in.Answers {
		_, n := utf8.DecodeRuneInString(a.Answer)
		lo = max(lo, n)
	}
	var best string
	for lo <= hi {
		mid := lo + (hi-lo)/2
		s := encode(mid)
		if len(s) <= sessions.MaxPromptBytes {
			best = s
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if best == "" {
		return "", fmt.Errorf("%w: synthesis instructions leave no room for source answers", sessions.ErrInvalid)
	}
	return best, nil
}

func (s *Server) synthesizeFanout(ctx context.Context, cwd, groupID, target, instructions, key string) (sessions.Response, error) {
	var empty sessions.Response
	if groupID == "" || !profileAlias.MatchString(target) || len(instructions) > sessions.MaxPromptBytes || len(key) > 128 || strings.ContainsRune(instructions+key, 0) || !utf8.ValidString(instructions) {
		return empty, sessions.ErrInvalid
	}
	if strings.TrimSpace(instructions) == "" {
		instructions = "Synthesize the answers. Attribute points of agreement and disagreement to the responding harnesses."
	}
	if err := s.authorizeNative(ctx, cwd, target, instructions); err != nil {
		return empty, err
	}
	h, err := s.nativeInventory()
	if err != nil {
		return empty, err
	}
	profiles, err := h.Profiles(cwd, "workspace")
	if err != nil {
		return empty, err
	}
	targetProfile, ok := profiles.Profiles[target]
	if !ok {
		return empty, fmt.Errorf("%w: unknown synthesis harness profile", sessions.ErrInvalid)
	}
	if err := s.authorizeProfile(ctx, cwd, target, targetProfile, instructions); err != nil {
		return empty, err
	}
	m, err := s.sessionManager()
	if err != nil {
		return empty, err
	}
	source, err := m.Do(ctx, cwd, sessions.Request{Op: "results", ID: groupID})
	if err != nil {
		return empty, err
	}
	if source.Group == nil {
		return empty, sessions.ErrNotFound
	}
	if !source.Done {
		return empty, fmt.Errorf("%w: wait for the source group to finish", sessions.ErrConflict)
	}
	input := synthesisInput{Instructions: instructions, SourceGroup: groupID, ExpectedResponses: len(source.Group.Children), SourceUsage: "Use the labeled responses as source material. Attribute excerpts as partial answers. Follow the operator instructions."}
	for _, c := range source.Group.Children {
		if c.Status != "completed" || !c.OutputAvailable || strings.TrimSpace(c.Final) == "" {
			continue
		}
		// Check originals before truncating or JSON-escaping: neither operation
		// may hide a sensitive suffix or a target-specific policy match.
		if err := s.authorizeProfile(ctx, cwd, c.Target, profiles.Profiles[c.Target], c.Final); err != nil {
			return empty, err
		}
		if err := s.authorizeProfile(ctx, cwd, target, targetProfile, c.Final); err != nil {
			return empty, err
		}
		input.Answers = append(input.Answers, synthesisAnswer{Harness: c.Target, TurnID: c.ID, Answer: c.Final})
	}
	if len(input.Answers) == 0 {
		return empty, fmt.Errorf("%w: the source group has no completed answers available for synthesis", sessions.ErrConflict)
	}
	prompt, err := boundedSynthesis(input)
	if err != nil {
		return empty, err
	}
	if err := s.authorizeProfile(ctx, cwd, target, targetProfile, prompt); err != nil {
		return empty, err
	}
	// Namespace the operator's key independently of ordinary fan-out submissions.
	// The manager fingerprints this complete new request, including the source ID.
	if key != "" {
		key = traceKey("fanout-synthesis", key)
	}
	return m.Do(ctx, cwd, sessions.Request{Op: "fanout", Targets: []string{target}, Prompt: prompt, Mode: "read-only", Key: key})
}
