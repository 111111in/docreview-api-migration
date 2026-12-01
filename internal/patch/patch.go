package patch

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/pmezard/go-difflib/difflib"
)

type Edit struct {
	Start, End  int
	Replacement string
}

// Apply returns the updated file after applying ordered, nonoverlapping byte edits.
func Apply(original string, edits []Edit) (string, error) {
	var out strings.Builder
	cursor := 0
	for _, edit := range edits {
		if edit.Start < cursor || edit.End < edit.Start || edit.End > len(original) {
			return "", fmt.Errorf("invalid or overlapping edit at byte %d", edit.Start)
		}
		out.WriteString(original[cursor:edit.Start])
		out.WriteString(edit.Replacement)
		cursor = edit.End
	}
	out.WriteString(original[cursor:])
	return out.String(), nil
}

var hunk = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// Unified renders a Git-applicable text patch for local edits that preserve
// whether the file ends with a newline.
func Unified(path, original, updated string) (string, error) {
	from := lines(original)
	to := lines(updated)
	raw, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A: from, B: to, FromFile: "a/" + path, ToFile: "b/" + path, Context: 3,
	})
	if err != nil || strings.HasSuffix(original, "\n") && strings.HasSuffix(updated, "\n") {
		return raw, err
	}
	var out strings.Builder
	var oldLine, newLine int
	inHunk := false
	for line := range strings.SplitAfterSeq(raw, "\n") {
		out.WriteString(line)
		if m := hunk.FindStringSubmatch(line); m != nil {
			oldLine, _ = strconv.Atoi(m[1])
			newLine, _ = strconv.Atoi(m[2])
			inHunk = true
			continue
		}
		if !inHunk || line == "" {
			continue
		}
		oldContext := line[0] == ' ' || line[0] == '-'
		newContext := line[0] == ' ' || line[0] == '+'
		if oldContext && oldLine == len(from) && !strings.HasSuffix(original, "\n") ||
			newContext && newLine == len(to) && !strings.HasSuffix(updated, "\n") {
			out.WriteString("\\ No newline at end of file\n")
		}
		if oldContext {
			oldLine++
		}
		if newContext {
			newLine++
		}
	}
	return out.String(), nil
}

func lines(text string) []string {
	if text == "" {
		return nil
	}
	items := strings.SplitAfter(text, "\n")
	if items[len(items)-1] == "" {
		return items[:len(items)-1]
	}
	items[len(items)-1] += "\n"
	return items
}
