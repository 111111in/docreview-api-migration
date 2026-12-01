// Package document extracts static request examples from Markdown.
package document

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"docreview/internal/contract"
)

type Example struct {
	ID      string
	File    string
	Line    int
	Section []string
	Anchor  string
	Nearby  []string
	Method  string
	Route   string
	Body    map[string]any
	Start   int
	End     int
	Shell   bool
}

type heading struct {
	level  int
	text   string
	anchor string
}

var (
	headingPattern  = regexp.MustCompile("^ {0,3}(#{1,6})[ \t]+(.+)")
	endpointPattern = regexp.MustCompile("(?i)\\b(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS|TRACE)[ \t]+(?:\x60)?(/[a-z0-9_./{}:%?=&~-]+)")
	requestPattern  = regexp.MustCompile("(?i)\\b(request|payload|body|input)\\b|请求|入参")
	responsePattern = regexp.MustCompile("(?i)\\b(response|output|result)\\b|响应|返回值")
	curlPattern     = regexp.MustCompile("(?m)^ {0,3}(?:\\$[ \t]+)?curl[ \t]+")
)

func Markdown(file, text string) *Page {
	page := newPage(file)
	var headings []heading
	var nearby []string
	current := page.sections[""]
	lines := strings.SplitAfter(text, "\n")
	offset := 0
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r\n")
		lineStart := offset
		offset += len(lines[i])
		marker, size, lang, fenced := fence(line)
		if !fenced {
			if sub := headingPattern.FindStringSubmatch(line); sub != nil {
				for len(headings) > 0 && headings[len(headings)-1].level >= len(sub[1]) {
					headings = headings[:len(headings)-1]
				}
				title := strings.TrimSpace(strings.TrimRight(sub[2], "#"))
				parent := ""
				if len(headings) != 0 {
					parent = headings[len(headings)-1].anchor
				}
				current = page.addSection(len(sub[1]), parent, title)
				headings = append(headings, heading{len(sub[1]), linkLabels(title), current.anchor})
				current.addLine(title, i+1)
				nearby = nil
			} else if line = strings.TrimSpace(line); line != "" {
				current.addLine(line, i+1)
				nearby = append(nearby, clip(linkLabels(line), 250))
				if len(nearby) > 3 {
					nearby = nearby[1:]
				}
			}
			continue
		}
		start := offset
		number := i + 2
		closed := false
		for i++; i < len(lines); i++ {
			lineStart = offset
			offset += len(lines[i])
			m, width, info, ok := fence(strings.TrimRight(lines[i], "\r\n"))
			if ok && m == marker && width >= size && info == "" {
				closed = true
				break
			}
		}
		if !closed {
			break
		}
		id := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", file, number)))
		ex := Example{
			ID: fmt.Sprintf("%x", id[:6]), File: file, Line: number,
			Anchor: current.anchor,
			Start:  start, End: lineStart, Nearby: slices.Clone(nearby),
		}
		for _, item := range headings {
			ex.Section = append(ex.Section, clip(item.text, 250))
		}
		block := text[ex.Start:ex.End]
		switch lang {
		case "json":
			if !requestExample(ex.Nearby, ex.Section) {
				continue
			}
			ex.Method, ex.Route = nearestEndpoint(nearby)
			// A heading directly above the block is equivalent to nearby prose.
			if ex.Method == "" && len(headings) > 0 {
				ex.Method, ex.Route = nearestEndpoint([]string{headings[len(headings)-1].text})
			}
			startTrim := len(block) - len(strings.TrimLeft(block, " \t\r\n"))
			ex.Line += strings.Count(block[:startTrim], "\n")
			ex.Start += startTrim
			ex.End -= len(block) - len(strings.TrimRight(block, " \t\r\n"))
		case "sh", "bash", "shell", "shell-session", "console", "curl", "":
			method, route, bodyStart, bodyEnd, ok := curlBody(block)
			if !ok {
				continue
			}
			ex.Method, ex.Route, ex.Shell = method, route, true
			ex.Start, ex.End = start+bodyStart, start+bodyEnd
			ex.Line += strings.Count(block[:bodyStart], "\n")
		default:
			continue
		}
		if ex.Start >= ex.End || ex.End-ex.Start > 32<<10 {
			continue
		}
		if err := contract.DecodeJSON(strings.NewReader(text[ex.Start:ex.End]), &ex.Body); err == nil && ex.Body != nil {
			page.Examples = append(page.Examples, ex)
		}
	}
	return page
}

func clip(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && text[n]&0xc0 == 0x80 {
		n--
	}
	return text[:n]
}

func fence(s string) (byte, int, string, bool) {
	trim := strings.TrimLeft(s, " ")
	if len(s)-len(trim) > 3 || len(trim) < 3 || (trim[0] != 0x60 && trim[0] != '~') {
		return 0, 0, "", false
	}
	marker := trim[0]
	size := 0
	for size < len(trim) && trim[size] == marker {
		size++
	}
	if size < 3 {
		return 0, 0, "", false
	}
	info := strings.Fields(trim[size:])
	if len(info) == 0 {
		return marker, size, "", true
	}
	return marker, size, strings.ToLower(info[0]), true
}

func requestExample(prose, headings []string) bool {
	for _, context := range [][]string{prose, headings} {
		for i := len(context) - 1; i >= 0; i-- {
			line := context[i]
			if responsePattern.MatchString(line) {
				return false
			}
			if requestPattern.MatchString(line) || endpointPattern.MatchString(line) {
				return true
			}
		}
	}
	return false
}

func nearestEndpoint(context []string) (string, string) {
	for i := len(context) - 1; i >= 0; i-- {
		matches := endpointPattern.FindAllStringSubmatch(context[i], 2)
		if len(matches) > 1 {
			break
		}
		if len(matches) == 1 {
			route, _, _ := strings.Cut(strings.TrimRight(matches[0][2], "."), "?")
			return strings.ToUpper(matches[0][1]), route
		}
	}
	return "", ""
}

type token struct {
	value  string
	start  int
	end    int
	single bool
}

// shellTokens recognizes static shell words. It neither evaluates expansions
// nor runs shell commands.
func shellTokens(block string, start int) ([]token, bool) {
	var result []token
	for i := start; i < len(block); {
		switch {
		case block[i] == ' ' || block[i] == '\t':
			i++
			continue
		case strings.HasPrefix(block[i:], "\\\r\n"):
			i += 3
			continue
		case strings.HasPrefix(block[i:], "\\\n"):
			i += 2
			continue
		case block[i] == '\r' || block[i] == '\n':
			return result, strings.TrimSpace(block[i:]) == ""
		}
		t := token{start: i}
		if quote := block[i]; quote == '\'' || quote == '"' {
			i++
			t.start = i
			for i < len(block) && block[i] != quote {
				if quote == '"' && block[i] == '\\' {
					i++
				}
				i++
			}
			if i >= len(block) {
				return nil, false
			}
			t.end, t.single = i, quote == '\''
			i++
			if i < len(block) && !strings.ContainsRune(" \t\r\n", rune(block[i])) {
				return nil, false
			}
		} else {
			for i < len(block) && !strings.ContainsRune(" \t\r\n'\"|;&\\", rune(block[i])) {
				i++
			}
			t.end = i
			if t.end == t.start {
				return nil, false
			}
		}
		t.value = block[t.start:t.end]
		result = append(result, t)
	}
	return result, true
}

func curlBody(block string) (string, string, int, int, bool) {
	match := curlPattern.FindStringIndex(block)
	if match == nil || strings.TrimSpace(block[:match[0]]) != "" {
		return "", "", 0, 0, false
	}
	tokens, ok := shellTokens(block, match[1])
	if !ok {
		return "", "", 0, 0, false
	}
	var method, route string
	var body token
	for i := 0; i < len(tokens); i++ {
		word := tokens[i].value
		switch word {
		case "-s", "--silent", "-S", "--show-error", "-f", "--fail", "-v", "--verbose":
			continue
		case "-X", "--request", "-H", "--header", "--url", "-d", "--data", "--data-raw", "--json":
			if i+1 == len(tokens) {
				return "", "", 0, 0, false
			}
			i++
			value := tokens[i]
			switch word {
			case "-X", "--request":
				method = strings.ToUpper(value.value)
			case "-H", "--header":
				continue
			case "--url":
				route = urlPath(value.value)
			default:
				if body.end != 0 || !value.single {
					return "", "", 0, 0, false
				}
				body = value
			}
		default:
			if route != "" || strings.HasPrefix(word, "-") {
				return "", "", 0, 0, false
			}
			route = urlPath(word)
			if route == "" {
				return "", "", 0, 0, false
			}
		}
	}
	if method == "" {
		method = "POST" // curl chooses POST when a data option is present.
	}
	return method, route, body.start, body.end, route != "" && body.end != 0
}

func urlPath(raw string) string {
	for _, prefix := range []string{"$BASE_URL", "\x24{BASE_URL}"} {
		if rest, ok := strings.CutPrefix(raw, prefix); ok && strings.HasPrefix(rest, "/") {
			raw = rest
			break
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https") || !strings.HasPrefix(u.Path, "/") {
		return ""
	}
	return u.Path
}
