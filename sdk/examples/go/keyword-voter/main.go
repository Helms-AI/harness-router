// Command keyword-voter is an example Harness Router process plugin. It
// contributes one voter.v1 voter to kernel.decision.voter and votes from
// keyword lists alone: it never calls a model.
//
// It uses only the public SDK module, as a third-party plugin would, and
// runs over stdin and stdout with serve.Run. D2, D3 and D4 use it as the
// reference process plugin.
package main

import (
	"context"
	"os"
	"strings"
	"unicode"

	sdk "github.com/ryanhelms/harness-router/sdk/go"
	"github.com/ryanhelms/harness-router/sdk/go/contract/voterv1"
	"github.com/ryanhelms/harness-router/sdk/go/serve"
	"github.com/ryanhelms/harness-router/sdk/go/wire"
)

func main() {
	// serve writes nothing but protocol frames; on failure the exit code
	// is the only signal, so no request text reaches stderr.
	if err := serve.Run(Plugin{}); err != nil {
		os.Exit(1)
	}
}

// Confidences of a confirm_rule verdict.
const (
	// ConfidenceHit is the confidence of a local verdict: one of the
	// rule's keyword phrases is in the text.
	ConfidenceHit voterv1.Probability = 0.9
	// ConfidenceMiss is the confidence of a provider verdict: none is.
	ConfidenceMiss voterv1.Probability = 0.6
)

// minWordLen is the shortest word that counts as a work-type keyword.
const minWordLen = 4

// Plugin is the keyword-voter plugin.
type Plugin struct{}

// Manifest asks for prompt.read, because every voter call carries the
// prompt label.
func (Plugin) Manifest() sdk.Manifest {
	desc := "Votes from keyword lists; the example voter.v1 process plugin."
	return sdk.Manifest{
		ID:          "keyword-voter",
		Version:     "0.1.0",
		Schema:      wire.SchemaVersionValue,
		Description: &desc,
		Grants:      []wire.Grant{"prompt.read"},
	}
}

// Register contributes the voter. It starts nothing.
func (Plugin) Register(r sdk.Registrar) error {
	return voterv1.Slot.Contribute(r, Voter{})
}

// Voter is the voter.v1 implementation.
type Voter struct{}

var _ voterv1.Voter = Voter{}

// Describe says the voter answers both questions.
func (Voter) Describe(context.Context, voterv1.DescribeRequest) (voterv1.DescribeReply, error) {
	return voterv1.DescribeReply{
		Name:      "Keyword voter",
		Questions: []voterv1.Question{voterv1.QuestionConfirmRule, voterv1.QuestionScoreWorkTypes},
	}, nil
}

// ConfirmRule votes local when one of the rule's keyword phrases appears,
// as whole words in any case, in the latest human text, and provider when
// none does. A rule without usable keywords gets provider at confidence 0:
// no opinion.
func (Voter) ConfirmRule(_ context.Context, req voterv1.ConfirmRuleRequest) (voterv1.ConfirmRuleReply, error) {
	text := words(req.LatestHuman)
	usable := false
	for _, k := range req.Rule.Keywords {
		phrase := words(k)
		if len(phrase) == 0 {
			continue
		}
		usable = true
		if containsPhrase(text, phrase) {
			return voterv1.ConfirmRuleReply{Decision: voterv1.DecisionLocal, Confidence: ConfidenceHit}, nil
		}
	}
	if !usable {
		return voterv1.ConfirmRuleReply{Decision: voterv1.DecisionProvider, Confidence: 0}, nil
	}
	return voterv1.ConfirmRuleReply{Decision: voterv1.DecisionProvider, Confidence: ConfidenceMiss}, nil
}

// ScoreWorkTypes scores each work type by the share of its keywords found
// in the prompt. A work type's keywords are the distinct words of at least
// four letters or digits in its ID, name and positive examples. A work type
// without keywords scores 0.
func (Voter) ScoreWorkTypes(_ context.Context, req voterv1.ScoreWorkTypesRequest) (voterv1.ScoreWorkTypesReply, error) {
	prompt := map[string]bool{}
	for _, w := range words(req.Prompt) {
		prompt[w] = true
	}
	matches := make([]voterv1.Match, 0, len(req.WorkTypes))
	for _, wt := range req.WorkTypes {
		keys := keywords(wt)
		hits := 0
		for k := range keys {
			if prompt[k] {
				hits++
			}
		}
		var p voterv1.Probability
		if len(keys) > 0 {
			p = voterv1.Probability(float64(hits) / float64(len(keys)))
		}
		matches = append(matches, voterv1.Match{WorkType: wt.ID, Probability: p})
	}
	return voterv1.ScoreWorkTypesReply{Matches: matches}, nil
}

// keywords returns the work type's keyword set.
func keywords(wt voterv1.WorkType) map[string]bool {
	keys := map[string]bool{}
	sources := append([]string{string(wt.ID), wt.Name}, wt.PositiveExamples...)
	for _, s := range sources {
		for _, w := range words(s) {
			if len([]rune(w)) >= minWordLen {
				keys[w] = true
			}
		}
	}
	return keys
}

// words splits s into lower-case runs of letters and digits.
func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// containsPhrase reports whether phrase occurs as consecutive words of text.
func containsPhrase(text, phrase []string) bool {
	for i := 0; i+len(phrase) <= len(text); i++ {
		match := true
		for j, w := range phrase {
			if text[i+j] != w {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
