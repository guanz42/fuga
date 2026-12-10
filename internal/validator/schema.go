package validator

import (
	"encoding/json"
	"strings"
)

// DesignReviewSchemaJSON returns a strict JSON Schema (compatible with OpenAI/Codex
// --output-schema and Claude --json-schema) binding design-review.json top-level fields,
// enums, and exact expectedModel / expectedDesignHash when provided.
func DesignReviewSchemaJSON(expectedModel, expectedDesignHash string) string {
	return buildReviewSchemaJSON(ModeDesign, expectedModel, expectedDesignHash)
}

// CodeReviewSchemaJSON returns a strict JSON Schema (compatible with OpenAI/Codex
// --output-schema and Claude --json-schema) binding findings.json top-level fields,
// enums, and exact expectedModel / expectedCheckpointSHA when provided.
func CodeReviewSchemaJSON(expectedModel, expectedCheckpointSHA string) string {
	return buildReviewSchemaJSON(ModeCode, expectedModel, expectedCheckpointSHA)
}

func buildReviewSchemaJSON(mode, expectedModel, expectedTarget string) string {
	modelProp := exactOrStringSchema(expectedModel)
	targetProp := exactOrStringSchema(expectedTarget)

	var locSchema map[string]any
	if mode == ModeDesign {
		locSchema = map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"file", "section", "paragraph", "line"},
			"properties": map[string]any{
				"file":      map[string]any{"type": "string"},
				"section":   map[string]any{"type": []string{"string", "null"}},
				"paragraph": map[string]any{"type": []string{"string", "null"}},
				"line":      map[string]any{"type": []string{"integer", "null"}},
			},
		}
	} else {
		locSchema = map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"file", "line"},
			"properties": map[string]any{
				"file": map[string]any{"type": "string"},
				"line": map[string]any{"type": "integer"},
			},
		}
	}

	findingSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"id", "severity", "location", "claim", "evidence", "suggestion", "status", "reason"},
		"properties": map[string]any{
			"id":         map[string]any{"type": "string"},
			"severity":   map[string]any{"type": "string", "enum": []string{SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow}},
			"location":   locSchema,
			"claim":      map[string]any{"type": "string"},
			"evidence":   map[string]any{"type": "string"},
			"suggestion": map[string]any{"type": "string"},
			"status":     map[string]any{"type": "string", "enum": []string{StatusOpen, StatusFixed, StatusRejected, StatusIgnored}},
			"reason":     map[string]any{"type": []string{"string", "null"}},
		},
	}

	targetKey := "checkpoint_sha"
	if mode == ModeDesign {
		targetKey = "design_hash"
	}
	root := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"reviewer_model", targetKey, "summary", "findings"},
		"properties": map[string]any{
			"reviewer_model": modelProp,
			targetKey:        targetProp,
			"summary":        map[string]any{"type": "string"},
			"findings": map[string]any{
				"type":  "array",
				"items": findingSchema,
			},
		},
	}

	raw, err := json.Marshal(root)
	if err != nil {
		return ""
	}
	return string(raw)
}

func exactOrStringSchema(val string) map[string]any {
	val = strings.TrimSpace(val)
	if val == "" {
		return map[string]any{"type": "string"}
	}
	return map[string]any{
		"type": "string",
		"enum": []string{val},
	}
}
