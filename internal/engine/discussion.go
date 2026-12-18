package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"

	"fuga/internal/config"
	"fuga/internal/gitops"
	"fuga/internal/prompt"
	"fuga/internal/provider"
)

type RequirementDraft struct {
	Title       string   `json:"title"`
	Goal        string   `json:"goal"`
	Scope       []string `json:"scope"`
	Constraints []string `json:"constraints"`
	NonGoals    []string `json:"non_goals"`
	Acceptance  []string `json:"acceptance"`
	Mode        string   `json:"suggested_mode"`
}

type RequirementAnalysis struct {
	Kind      string `json:"kind"`
	Reply     string `json:"reply"`
	Questions []struct {
		Text           string   `json:"text"`
		Options        []string `json:"options"`
		Recommendation string   `json:"recommendation"`
		Reason         string   `json:"reason"`
	} `json:"questions"`
	Blockers []string `json:"blockers"`
	Evidence []struct {
		Path  string `json:"path"`
		Start int    `json:"start"`
		End   int    `json:"end"`
	} `json:"evidence"`
	Draft         *RequirementDraft `json:"draft"`
	SuggestedNote string            `json:"suggested_note,omitempty"`
}

func (d RequirementDraft) Valid() bool {
	if !requirementText(d.Title, 120) || strings.Contains(d.Title, "\n") || !requirementText(d.Goal, 1000) ||
		len(d.Scope) == 0 || len(d.Acceptance) == 0 {
		return false
	}
	switch d.Mode {
	case "bug", "feature", "feature_design", "feature_design_pause":
	default:
		return false
	}
	for _, items := range [][]string{d.Scope, d.Constraints, d.NonGoals, d.Acceptance} {
		if len(items) > 12 || len([]rune(strings.Join(items, "\n"))) > 1000 {
			return false
		}
		for _, item := range items {
			if !requirementText(item, 500) || strings.Contains(item, "\n") {
				return false
			}
		}
	}
	return true
}

func requirementText(s string, max int) bool {
	if strings.TrimSpace(s) == "" || len([]rune(s)) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' {
			return false
		}
	}
	return true
}

type DesignInquiry struct {
	Content string         `json:"content"`
	Answers map[int]string `json:"answers"`
	Notes   []string       `json:"notes"`
}

type DiscussionInput struct {
	Design         *DesignInquiry              `json:"design,omitempty"`
	DraftRequested bool                        `json:"draft_requested"`
	Commit         string                      `json:"commit"`
	Previous       *RequirementAnalysis        `json:"previous"`
	Messages       []string                    `json:"messages"`
	Documents      []gitops.DiscussionDocument `json:"documents"`
}

func AnalyzeDiscussion(ctx context.Context, cfg config.DiscussionProviderConfig, req provider.RunRequest,
	in DiscussionInput, probe bool,
) (RequirementAnalysis, provider.RunResult, bool, error) {
	if probe {
		req.Prompt = "Reply with the word ready. Do not use tools."
	} else {
		body, err := json.Marshal(in)
		if err != nil {
			return RequirementAnalysis{}, provider.RunResult{}, true, err
		}
		instructions := prompt.DiscussionAnalysis
		req.OutputSchemaJSON = prompt.DiscussionSchema
		if in.Design != nil {
			instructions = prompt.DesignAnswer
			req.OutputSchemaJSON = prompt.DesignAnswerSchema
		}
		req.Prompt = instructions + "\n\nINPUT JSON\n" + string(body)
	}
	out, cleared, err := provider.RunDiscussion(ctx, cfg, req)
	if err != nil || probe {
		return RequirementAnalysis{}, out, cleared, err
	}
	if in.Design != nil {
		answer, err := parseDesignAnswer(out.OutputText)
		return answer, out, cleared, err
	}
	result, err := parseRequirementAnalysis(out.OutputText, in.Documents)
	return result, out, cleared, err
}

func parseDesignAnswer(raw string) (RequirementAnalysis, error) {
	var answer struct {
		Reply         string `json:"reply"`
		SuggestedNote string `json:"suggested_note"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(raw) > 16<<10 || !uniqueJSON(json.NewDecoder(strings.NewReader(raw)), 0) ||
		dec.Decode(&answer) != nil || dec.Decode(new(any)) != io.EOF || !requirementText(answer.Reply, 2000) {
		return RequirementAnalysis{}, errors.New("invalid design answer")
	}
	note := strings.TrimSpace(answer.SuggestedNote)
	if note != "" && !requirementText(note, 500) {
		return RequirementAnalysis{}, errors.New("invalid design suggested_note")
	}
	return RequirementAnalysis{Kind: "answer", Reply: answer.Reply, SuggestedNote: note}, nil
}

func parseRequirementAnalysis(raw string, docs []gitops.DiscussionDocument) (RequirementAnalysis, error) {
	var a RequirementAnalysis
	if len(raw) > 48<<10 || !uniqueJSON(json.NewDecoder(strings.NewReader(raw)), 0) {
		return a, errors.New("invalid analysis JSON")
	}
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return a, err
	}
	if dec.Decode(new(any)) != io.EOF {
		return a, errors.New("unexpected trailing analysis output")
	}
	if !requirementText(a.Reply, 2000) || len(a.Questions) > 3 || len(a.Evidence) > 12 || len(a.Blockers) > 12 {
		return a, errors.New("invalid analysis content")
	}
	switch a.Kind {
	case "ask":
		if len(a.Questions) == 0 {
			return a, errors.New("missing questions")
		}
	case "draft":
		if a.Draft == nil {
			return a, errors.New("missing draft")
		}
	default:
		return a, errors.New("invalid analysis kind")
	}
	if a.Draft != nil && !a.Draft.Valid() {
		return a, errors.New("invalid draft")
	}
	for _, b := range a.Blockers {
		if !requirementText(b, 400) {
			return a, errors.New("invalid blocker")
		}
	}
	for _, q := range a.Questions {
		if !requirementText(q.Text, 400) || len(q.Options) > 4 ||
			len([]rune(q.Reason)) > 400 || len([]rune(q.Recommendation)) > 400 {
			return a, errors.New("invalid question")
		}
		for _, option := range q.Options {
			if !requirementText(option, 300) {
				return a, errors.New("invalid option")
			}
		}
	}
	for _, e := range a.Evidence {
		valid := false
		for _, doc := range docs {
			if doc.Path == e.Path && e.Start > 0 && e.End >= e.Start && e.End <= 1+strings.Count(doc.Text, "\n") {
				valid = true
			}
		}
		if !valid {
			return a, errors.New("invalid evidence reference")
		}
	}
	return a, nil
}

func uniqueJSON(d *json.Decoder, depth int) bool {
	if depth > 8 {
		return false
	}
	t, err := d.Token()
	if err != nil {
		return false
	}
	switch t {
	case json.Delim('{'):
		keys := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			k, ok := key.(string)
			if err != nil || !ok || keys[strings.ToLower(k)] {
				return false
			}
			keys[strings.ToLower(k)] = true
			if !uniqueJSON(d, depth+1) {
				return false
			}
		}
		_, err = d.Token()
	case json.Delim('['):
		for d.More() {
			if !uniqueJSON(d, depth+1) {
				return false
			}
		}
		_, err = d.Token()
	}
	return err == nil
}
