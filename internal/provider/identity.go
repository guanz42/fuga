package provider

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Model identity verification errors.
var (
	ErrUnknownModelIdentity = errors.New("unknown model identity")
	ErrSameModelIdentity    = errors.New("dev and review resolved to the same model identity")
	ErrModelIdentityDrifted = errors.New("runtime model identity drifted from frozen binding")
)

var (
	contextWindowSuffixRe = regexp.MustCompile(`\[[0-9]+[kmg]\]$`)
	effortColonSuffixRe   = regexp.MustCompile(`:(off|none|low|medium|high|xhigh|max)$`)
	effortParenSuffixRe   = regexp.MustCompile(`\s*\((off|none|low|medium|high|xhigh|max)\)$`)
)

// verifiedModelAliases maps explicitly verified equivalent model identifiers to a canonical name.
// Keep conservative: only register aliases proven identical by provider documentation or measurement.
var verifiedModelAliases = map[string]string{}

// NormalizeModelID normalizes a raw model identifier from trusted provider metadata by:
//  1. trimming whitespace and lowercasing,
//  2. stripping trailing reasoning/thinking suffixes (":high", "(high)") and context window brackets ("[1m]"),
//  3. stripping routing namespace prefixes before the final "/" (e.g. "workbuddy/deepseek-v4.1-flash" -> "deepseek-v4.1-flash"),
//  4. collapsing internal whitespace into hyphens (e.g. "Gemini 4 Neon (High)" -> "gemini-4-neon"),
//  5. applying explicitly verified aliases.
func NormalizeModelID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	for {
		prev := s
		s = strings.TrimSpace(effortColonSuffixRe.ReplaceAllString(s, ""))
		s = strings.TrimSpace(contextWindowSuffixRe.ReplaceAllString(s, ""))
		s = strings.TrimSpace(effortParenSuffixRe.ReplaceAllString(s, ""))
		if s == prev {
			break
		}
	}
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = strings.TrimSpace(s[idx+1:])
	}
	if fields := strings.Fields(s); len(fields) > 0 {
		s = strings.Join(fields, "-")
	} else {
		s = ""
	}
	if s == "" {
		return ""
	}
	if canonical, ok := verifiedModelAliases[s]; ok {
		return canonical
	}
	return s
}

// AssertHeterogeneous verifies that both dev and review model identities are known and distinct.
// Two models are considered identical if either their trimmed lowercase raw identifiers match
// or their normalized identifiers match.
func AssertHeterogeneous(devModel, reviewModel string) error {
	rawDev := strings.ToLower(strings.TrimSpace(devModel))
	rawRev := strings.ToLower(strings.TrimSpace(reviewModel))
	normDev := NormalizeModelID(devModel)
	normRev := NormalizeModelID(reviewModel)

	if normDev == "" || normRev == "" {
		return fmt.Errorf("%w: dev=%q review=%q", ErrUnknownModelIdentity, devModel, reviewModel)
	}
	if rawDev == rawRev || normDev == normRev {
		return fmt.Errorf("%w: dev=%q (%s) review=%q (%s)", ErrSameModelIdentity, devModel, normDev, reviewModel, normRev)
	}
	return nil
}

// VerifyRuntimeIdentity checks that an execution's reported model identity is known,
// matches the frozen binding for its role, and remains distinct from the peer role's frozen model.
func VerifyRuntimeIdentity(got ModelIdentity, frozenSelf, frozenPeer string) error {
	actual := NormalizeModelID(got.ActualModel)
	if actual == "" {
		actual = NormalizeModelID(got.RawModel)
	}
	if actual == "" || strings.TrimSpace(got.MetadataSource) == "" {
		return fmt.Errorf("%w: actual=%q source=%q", ErrUnknownModelIdentity, got.ActualModel, got.MetadataSource)
	}
	expectedSelf := NormalizeModelID(frozenSelf)
	if expectedSelf == "" {
		return fmt.Errorf("%w: frozen role model is empty", ErrUnknownModelIdentity)
	}
	if peer := NormalizeModelID(frozenPeer); peer != "" && actual == peer {
		return fmt.Errorf("%w: runtime model %q matches peer role model %q", ErrSameModelIdentity, actual, peer)
	}
	if actual != expectedSelf {
		return fmt.Errorf("%w: got %q (raw=%q), frozen %q", ErrModelIdentityDrifted, actual, got.RawModel, expectedSelf)
	}
	return nil
}
