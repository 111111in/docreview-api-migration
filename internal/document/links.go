package document

import (
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"docreview/internal/contract"
)

const maxReferenceDepth = 2
const maxReferenceVisits = 12

type Page struct {
	File     string
	Examples []Example
	sections map[string]*section
	order    []*section
	suffixes map[string]int
}

type section struct {
	anchor string
	parent string
	level  int
	index  int
	lines  []textLine
	links  []reference
}

type textLine struct {
	number int
	text   string
}

type reference struct {
	line   int
	target string
}

type LinkHop struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Target string `json:"target"`
}

type LinkEvidence struct {
	Operation string    `json:"operation"`
	File      string    `json:"file"`
	Line      int       `json:"line"`
	Quote     string    `json:"quote"`
	Hops      []LinkHop `json:"hops"`
}

type Links struct {
	pages      map[string]*Page
	operations map[string]*contract.Operation
	sections   map[*section][]LinkEvidence
}

var (
	inlineLink   = regexp.MustCompile(`\[([^\]\r\n]+)\]\([ \t]*(?:<([^>\r\n]+)>|([^\s()<>]+))(?:[ \t]+(?:"[^"\r\n]*"|'[^'\r\n]*'))?[ \t]*\)`)
	inlineCode   = regexp.MustCompile("\x60+[^\x60]*\x60+")
	customAnchor = regexp.MustCompile(`\s+\{#([\pL\pN_-]+)\}$`)
	apiLabel     = regexp.MustCompile(`(?i)\b((api|endpoint) (docs?|documentation|schema)|reference|contract|request schema)\b|接口|契约|请求规范`)
)

func newPage(file string) *Page {
	root := &section{}
	return &Page{File: file, sections: map[string]*section{"": root}, order: []*section{root}, suffixes: make(map[string]int)}
}

func (p *Page) addSection(level int, parent, heading string) *section {
	anchor := headingSlug(heading)
	base := anchor
	if base == "" {
		base = "section"
		anchor = base
	}
	for p.sections[anchor] != nil {
		p.suffixes[base]++
		anchor = base + "-" + strconv.Itoa(p.suffixes[base])
	}
	item := &section{anchor: anchor, parent: parent, level: level, index: len(p.order)}
	p.order = append(p.order, item)
	p.sections[anchor] = item
	return item
}

func headingSlug(heading string) string {
	if match := customAnchor.FindStringSubmatch(heading); match != nil {
		return match[1]
	}
	var out strings.Builder
	for _, r := range strings.ToLower(linkLabels(heading)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_':
			out.WriteRune(r)
		case unicode.IsSpace(r):
			out.WriteByte('-')
		}
	}
	return out.String()
}

func linkLabels(line string) string {
	return inlineLink.ReplaceAllString(line, "$1")
}

func (s *section) addLine(line string, number int) {
	// Keep a bounded set of evidence lines per section.
	if len(s.lines) < 48 {
		s.lines = append(s.lines, textLine{number, clip(linkLabels(line), 400)})
	}
	if len(s.links) >= 24 {
		return
	}
	// A link-shaped string in inline code is just an example.
	line = clip(line, 4096)
	codeSpans := inlineCode.FindAllStringIndex(line, -1)
	for _, span := range inlineLink.FindAllStringSubmatchIndex(line, 12) {
		if span[0] > 0 && (line[span[0]-1] == '!' || line[span[0]-1] == '\\') {
			continue
		}
		inCode := false
		for _, code := range codeSpans {
			if span[0] >= code[0] && span[0] < code[1] {
				inCode = true
				break
			}
		}
		if inCode || !apiLabel.MatchString(line[span[2]:span[3]]) {
			continue
		}
		start, end := span[4], span[5]
		if start < 0 {
			start, end = span[6], span[7]
		}
		if dest := line[start:end]; len(dest) <= 400 {
			s.links = append(s.links, reference{number, dest})
			if len(s.links) == 24 {
				break
			}
		}
	}
}

func NewLinks(pages map[string]*Page, operations map[string]*contract.Operation) *Links {
	return &Links{pages: pages, operations: operations, sections: make(map[*section][]LinkEvidence)}
}

type target struct {
	file, anchor string
}

func localTarget(file, raw string) (target, bool) {
	uri, err := url.Parse(raw)
	if err != nil || uri.Scheme != "" || uri.Host != "" || uri.User != nil ||
		uri.RawQuery != "" || strings.HasPrefix(uri.Path, "/") || strings.ContainsAny(uri.Path, "\\:\r\n\t") {
		return target{}, false
	}
	if uri.Path != "" {
		file = path.Join(path.Dir(file), uri.Path)
	}
	if !fs.ValidPath(file) || !strings.EqualFold(path.Ext(file), ".md") {
		return target{}, false
	}
	return target{file, uri.Fragment}, true
}

// Resolve walks only indexed Markdown references and returns one evidence
// chain per possible operation. Multiple chains that disagree stay visible.
func (l *Links) Resolve(ex Example) []LinkEvidence {
	page := l.pages[ex.File]
	if page == nil {
		return nil
	}
	seen := map[target]bool{{ex.File, ex.Anchor}: true}
	var queue []struct {
		from target
		hops []LinkHop
	}
	enqueue := func(file string, ref reference, hops []LinkHop) {
		if len(seen) > maxReferenceVisits || len(hops) >= maxReferenceDepth {
			return
		}
		dest, ok := localTarget(file, ref.target)
		if !ok || seen[dest] {
			return
		}
		p := l.pages[dest.file]
		if p == nil || p.sections[dest.anchor] == nil {
			return
		}
		seen[dest] = true
		display := dest.file
		if dest.anchor != "" {
			display += "#" + dest.anchor
		}
		chain := append(append([]LinkHop(nil), hops...), LinkHop{file, ref.line, display})
		queue = append(queue, struct {
			from target
			hops []LinkHop
		}{dest, chain})
	}
	current := page.sections[ex.Anchor]
	for level := 0; current != nil && level < 2; level++ {
		for i := len(current.links) - 1; i >= 0; i-- {
			ref := current.links[i]
			if ref.line < ex.Line {
				enqueue(ex.File, ref, nil)
			}
		}
		if current.parent == "" {
			break
		}
		current = page.sections[current.parent]
	}
	var evidence []LinkEvidence
	found := make(map[string]bool)
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		page := l.pages[next.from.file]
		root := page.sections[next.from.anchor]
		var unresolved []*section
		hasClaims := false
		for _, part := range page.order[root.index:] {
			if part != root && part.level <= root.level {
				break
			}
			results := l.claims(page.File, part)
			if len(results) == 0 {
				unresolved = append(unresolved, part)
				continue
			}
			hasClaims = true
			for _, item := range results {
				if !found[item.Operation] {
					found[item.Operation] = true
					item.Hops = next.hops
					evidence = append(evidence, item)
				}
			}
		}
		if !hasClaims {
			for _, part := range unresolved {
				for _, ref := range part.links {
					enqueue(page.File, ref, next.hops)
				}
			}
		}
	}
	return evidence
}

func (l *Links) claims(file string, part *section) []LinkEvidence {
	if results, ok := l.sections[part]; ok {
		return results
	}
	var results []LinkEvidence
	seen := make(map[string]bool)
	add := func(key string, line textLine) {
		if key != "" && !seen[key] {
			seen[key] = true
			results = append(results, LinkEvidence{Operation: key, File: file, Line: line.number, Quote: line.text})
		}
	}
	for _, line := range part.lines {
		for _, match := range endpointPattern.FindAllStringSubmatch(line.text, 12) {
			route, _, _ := strings.Cut(strings.TrimRight(match[2], "."), "?")
			key, _ := Explicit(Example{Method: strings.ToUpper(match[1]), Route: route}, l.operations)
			add(key, line)
		}
	}
	if len(results) == 0 {
		ids := make([]string, 0, len(l.operations))
		for key := range l.operations {
			ids = append(ids, key)
		}
		slices.Sort(ids)
		for _, line := range part.lines {
			for _, key := range ids {
				if exactToken(line.text, l.operations[key].ID) {
					add(key, line)
				}
			}
		}
	}
	l.sections[part] = results
	return results
}
