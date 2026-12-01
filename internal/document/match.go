package document

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"docreview/internal/contract"
)

type Candidate struct {
	Key          string   `json:"key"`
	OperationID  string   `json:"operation_id,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	RequestKeys  []string `json:"request_keys,omitempty"`
	MatchedTerms []string `json:"matched_terms,omitempty"`
	Score        int      `json:"score"`
	Evidence     string   `json:"evidence,omitempty"`
	Strong       bool     `json:"-"`
}

// Explicit uses the literal endpoint and HTTP method. If more than one path
// matches, a static segment takes precedence over a path parameter.
func Explicit(ex Example, operations map[string]*contract.Operation) (string, bool) {
	if ex.Method == "" {
		return "", false
	}
	key := ex.Method + " " + ex.Route
	if operations[key] != nil {
		return key, true
	}
	best, score := "", -1
	for candidate, op := range operations {
		if op.Method != ex.Method {
			continue
		}
		strength, ok := routeMatch(ex.Route, op.Path)
		if !ok {
			continue
		}
		if strength > score {
			best, score = candidate, strength
		} else if strength == score {
			best = ""
		}
	}
	return best, true
}

func routeMatch(actual, template string) (int, bool) {
	left := strings.Split(strings.TrimPrefix(actual, "/"), "/")
	right := strings.Split(strings.TrimPrefix(template, "/"), "/")
	if len(left) != len(right) {
		return 0, false
	}
	score := 0
	for i, segment := range right {
		if strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
			if left[i] == "" {
				return 0, false
			}
			continue
		}
		if segment != left[i] {
			return 0, false
		}
		score++
	}
	return score, true
}

var nonTerms = map[string]bool{
	"a": true, "an": true, "for": true, "the": true, "of": true, "with": true, "to": true,
	"and": true, "api": true, "request": true, "example": true, "body": true, "payload": true,
	"json": true, "v1": true, "v2": true, "post": true, "get": true, "put": true, "patch": true,
	"delete": true, "using": true, "send": true,
}

var camelPattern = regexp.MustCompile("([a-z0-9])([A-Z])")

func terms(s string) map[string]bool {
	s = camelPattern.ReplaceAllString(s, "$1 $2")
	out := make(map[string]bool)
	for _, token := range strings.FieldsFunc(strings.ToLower(s), func(c rune) bool {
		return !unicode.IsLetter(c) && !unicode.IsDigit(c)
	}) {
		if len(token) < 2 || nonTerms[token] {
			continue
		}
		if _, err := strconv.Atoi(token); err == nil {
			continue
		}
		if len(token) > 4 && strings.HasSuffix(token, "s") && !strings.HasSuffix(token, "ss") {
			token = strings.TrimSuffix(token, "s")
		}
		out[token] = true
	}
	return out
}

func exactToken(text, token string) bool {
	if token == "" {
		return false
	}
	for i := 0; i < len(text); {
		at := strings.Index(text[i:], token)
		if at < 0 {
			break
		}
		start := i + at
		end := start + len(token)
		word := func(b byte) bool {
			return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
		}
		if (start == 0 || !word(text[start-1])) && (end == len(text) || !word(text[end])) {
			return true
		}
		i = end
	}
	return false
}

// Rank includes unchanged operations. Otherwise an unrelated example might be
// assigned to the only operation touched by the PR.
func Rank(ex Example, operations map[string]*contract.Operation) []Candidate {
	near := strings.Join(ex.Nearby, " ")
	sections := strings.Join(ex.Section, " ")
	context := terms(strings.Join([]string{sections, near}, " "))
	var out []Candidate
	for _, op := range operations {
		candidate := Candidate{Key: op.Key, OperationID: op.ID, Summary: clip(op.Summary, 200)}
		for term := range terms(op.Path + " " + op.ID + " " + op.Summary) {
			if context[term] {
				candidate.MatchedTerms = append(candidate.MatchedTerms, term)
			}
		}
		slices.Sort(candidate.MatchedTerms)
		// Require some textual connection even when the same body keys appear.
		if len(candidate.MatchedTerms) == 0 {
			continue
		}
		candidate.Score = 3 * len(candidate.MatchedTerms)
		if quote := closestQuote(ex, func(line string) bool { return exactToken(line, op.ID) }); quote != "" {
			candidate.Score += 20
			candidate.Strong = true
			candidate.Evidence = quote
		} else if quote := closestQuote(ex, func(line string) bool { return strings.Contains(line, op.Key) }); quote != "" {
			candidate.Score += 18
			candidate.Strong = true
			candidate.Evidence = quote
		} else {
			candidate.Evidence = strings.Join(candidate.MatchedTerms, ", ")
		}
		for name := range op.Fields {
			candidate.RequestKeys = append(candidate.RequestKeys, name)
		}
		slices.Sort(candidate.RequestKeys)
		if len(candidate.RequestKeys) > 15 {
			candidate.RequestKeys = candidate.RequestKeys[:15]
		}
		out = append(out, candidate)
	}
	slices.SortFunc(out, func(a, b Candidate) int {
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out
}

func closestQuote(ex Example, match func(string) bool) string {
	for _, lines := range [][]string{ex.Nearby, ex.Section} {
		for i := len(lines) - 1; i >= 0; i-- {
			if match(lines[i]) {
				return lines[i]
			}
		}
	}
	return ""
}

func ResolveContext(ranked []Candidate) string {
	if len(ranked) == 0 {
		return ""
	}
	best := ranked[0]
	if !best.Strong && len(best.MatchedTerms) < 2 {
		return ""
	}
	if len(ranked) > 1 && best.Score-ranked[1].Score < 3 {
		return ""
	}
	return best.Key
}
