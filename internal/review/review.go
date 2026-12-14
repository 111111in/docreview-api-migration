// Package review orchestrates evidence gathering, repair and independent checks.
package review

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"docreview/internal/contract"
	"docreview/internal/document"
	"docreview/internal/model"
	"docreview/internal/patch"
	"docreview/internal/source"
)

const (
	Rules   = "rules"
	Context = "context"
	Links   = "links"
	Model   = "model"
)

type Options struct {
	Spec     string
	DocRoots []string
	Mode     string
	Resolver model.Resolver
	ModelMax int
}

type Report struct {
	Mode       string            `json:"mode"`
	Base       string            `json:"base,omitempty"`
	Head       string            `json:"head,omitempty"`
	Spec       string            `json:"spec"`
	Changes    []contract.Change `json:"changes"`
	Findings   []Finding         `json:"findings"`
	Trace      []Trace           `json:"trace"`
	Files      int               `json:"files_scanned"`
	Examples   int               `json:"examples_scanned"`
	Patched    int               `json:"validated_repairs"`
	ModelCalls int               `json:"model_requests"`
	Warnings   []string          `json:"warnings,omitempty"`
	Patch      string            `json:"-"`
}

type Finding struct {
	RepairedBody map[string]any    `json:"-"`
	Operation    string            `json:"operation"`
	File         string            `json:"file"`
	Line         int               `json:"line"`
	Changes      []contract.Change `json:"changes"`
	MatchedBy    string            `json:"matched_by"`
	Evidence     string            `json:"evidence"`
	BeforeValid  bool              `json:"old_schema_valid"`
	HeadValid    bool              `json:"new_schema_valid_before_patch"`
	Repair       string            `json:"repair"`
}

type Trace struct {
	ID         string                  `json:"id"`
	File       string                  `json:"file"`
	Line       int                     `json:"line"`
	Stage      string                  `json:"stage"`
	Outcome    string                  `json:"outcome"`
	Operation  string                  `json:"operation,omitempty"`
	Candidates []document.Candidate    `json:"candidates,omitempty"`
	References []document.LinkEvidence `json:"references,omitempty"`
	Tools      []string                `json:"tools,omitempty"`
}

type state struct {
	opts       Options
	report     *Report
	base       *contract.Document
	head       *contract.Document
	changes    map[string][]contract.Change
	links      *document.Links
	modelTried int
}

type edit = patch.Edit

func Run(ctx context.Context, base, head source.Snapshot, opts Options) (*Report, error) {
	if opts.Mode != Rules && opts.Mode != Context && opts.Mode != Links && opts.Mode != Model {
		return nil, fmt.Errorf("unknown mode %q", opts.Mode)
	}
	if opts.Mode == Model && (opts.Resolver == nil || opts.ModelMax < 1) {
		return nil, fmt.Errorf("model mode needs a resolver and a positive model budget")
	}
	baseSpec, err := load(ctx, base, opts.Spec)
	if err != nil {
		return nil, fmt.Errorf("base snapshot: %w", err)
	}
	headSpec, err := load(ctx, head, opts.Spec)
	if err != nil {
		return nil, fmt.Errorf("head snapshot: %w", err)
	}
	changes, err := contract.Compare(ctx, baseSpec, headSpec)
	if err != nil {
		return nil, err
	}
	s := state{
		opts:   opts,
		report: &Report{Mode: opts.Mode, Spec: opts.Spec, Changes: []contract.Change{}, Findings: []Finding{}, Trace: []Trace{}},
		base:   baseSpec, head: headSpec, changes: changes,
	}
	for _, key := range slices.Sorted(maps.Keys(s.changes)) {
		s.report.Changes = append(s.report.Changes, s.changes[key]...)
	}
	for _, operation := range contract.UnverifiedRetirements(baseSpec, headSpec) {
		s.report.Warnings = append(s.report.Warnings, "request schema requires manual retirement verification: "+operation)
	}
	if len(s.changes) == 0 {
		return s.report, nil
	}
	paths, err := head.Markdown(opts.DocRoots)
	if err != nil {
		return nil, err
	}
	pages := make(map[string]*document.Page)
	texts := make(map[string]string)
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := head.Read(path)
		if err != nil {
			return nil, fmt.Errorf("read documentation %s: %w", path, err)
		}
		s.report.Files++
		original := string(data)
		page := document.Markdown(path, original)
		s.report.Examples += len(page.Examples)
		if s.report.Examples > 4096 {
			return nil, fmt.Errorf("documentation analysis exceeds 4096 request examples")
		}
		pages[path] = page
		if len(page.Examples) > 0 {
			texts[path] = original
		}
	}
	if opts.Mode == Links || opts.Mode == Model {
		s.links = document.NewLinks(pages, headSpec.Operations)
	}
	var patch strings.Builder
	for _, path := range paths {
		original := texts[path]
		var edits []edit
		for _, example := range pages[path].Examples {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			change, err := s.check(ctx, example, original)
			if err != nil {
				return nil, fmt.Errorf("%s:%d: %w", path, example.Line, err)
			}
			if change != nil {
				edits = append(edits, *change)
			}
		}
		if len(edits) != 0 {
			diff, err := unifiedPatch(path, original, edits)
			if err != nil {
				return nil, err
			}
			patch.WriteString(diff)
		}
	}
	s.report.Patch = patch.String()
	return s.report, nil
}

func load(ctx context.Context, snapshot source.Snapshot, name string) (*contract.Document, error) {
	data, err := snapshot.Read(name)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	parsed, err := contract.Parse(ctx, data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return parsed, nil
}

func (s *state) link(ctx context.Context, ex document.Example) (key, matchedBy, evidence string) {
	trace := Trace{ID: ex.ID, File: ex.File, Line: ex.Line, Stage: "link_example"}
	defer func() {
		trace.Operation = key
		trace.Outcome = matchedBy
		s.report.Trace = append(s.report.Trace, trace)
	}()
	if operation, attempted := document.Explicit(ex, s.head.Operations); attempted {
		if operation == "" {
			return "", "unresolved_explicit", ex.Method + " " + ex.Route
		}
		return operation, "explicit_endpoint", ex.Method + " " + ex.Route
	}
	if s.opts.Mode == Rules {
		return "", "no_explicit_endpoint", ""
	}
	ranked := document.Rank(ex, s.head.Operations)
	trace.Candidates = ranked[:min(len(ranked), model.MaxCandidates)]
	if operation := document.ResolveContext(ranked); operation != "" {
		return operation, "section_context", ranked[0].Evidence
	}
	if s.links != nil {
		trace.References = s.links.Resolve(ex)
		switch len(trace.References) {
		case 0:
		case 1:
			proof := trace.References[0]
			var chain []string
			for _, hop := range proof.Hops {
				chain = append(chain, fmt.Sprintf("%s:%d → %s", hop.File, hop.Line, hop.Target))
			}
			chain = append(chain, fmt.Sprintf("%s:%d %s", proof.File, proof.Line, proof.Quote))
			return proof.Operation, "linked_reference", strings.Join(chain, " · ")
		default:
			return "", "conflicting_references", ""
		}
	}
	if s.opts.Mode == Model && len(ranked) > 0 && s.modelTried < s.opts.ModelMax {
		s.modelTried++
		keys := slices.Sorted(maps.Keys(ex.Body))
		decision, err := s.opts.Resolver.Resolve(ctx, model.Input{
			Section: ex.Section, Nearby: ex.Nearby, BodyKeys: keys[:min(len(keys), 15)], Candidates: ranked,
		})
		s.report.ModelCalls += decision.Requests
		trace.Tools = decision.Tools
		if err != nil {
			s.report.Warnings = append(s.report.Warnings, fmt.Sprintf("%s:%d: %v", ex.File, ex.Line, err))
			return "", "model_unavailable", ""
		}
		if decision.Evidence != "" && slices.ContainsFunc(trace.Candidates, func(candidate document.Candidate) bool {
			return candidate.Key == decision.Operation
		}) {
			return decision.Operation, "model_tool", decision.Evidence
		}
	}
	return "", "context_unresolved", ""
}

func (s *state) check(ctx context.Context, ex document.Example, original string) (*edit, error) {
	key, matchedBy, evidence := s.link(ctx, ex)
	modelOnly := matchedBy == "model_tool"
	if modelOnly {
		s.report.Warnings = append(s.report.Warnings, fmt.Sprintf("%s:%d: model-only endpoint association requires independent review", ex.File, ex.Line))
	}
	if len(s.changes[key]) == 0 {
		return nil, nil
	}
	oldSchema, err := s.base.Validator(s.base.Operations[key].Pointer)
	if err != nil {
		return nil, err
	}
	newOperation := s.head.Operations[key]
	newSchema, err := s.head.Validator(newOperation.Pointer)
	if err != nil {
		return nil, err
	}
	trace := Trace{ID: ex.ID, File: ex.File, Line: ex.Line, Stage: "validate_example", Operation: key}
	defer func() { s.report.Trace = append(s.report.Trace, trace) }()
	headValid := newSchema.Validate(ex.Body) == nil
	if oldSchema.Validate(ex.Body) != nil {
		if headValid {
			trace.Outcome = "up_to_date"
			return nil, nil
		}
		trace.Outcome = "invalid_before_change"
		return nil, nil
	}
	finding := Finding{
		Operation: key, File: ex.File, Line: ex.Line, MatchedBy: matchedBy, Evidence: evidence,
		BeforeValid: true, HeadValid: headValid, Repair: "manual_review",
	}
	next := maps.Clone(ex.Body)
	canRepair := !modelOnly
	for _, change := range s.changes[key] {
		value, present := ex.Body[change.Field]
		switch change.Kind {
		case contract.Required:
			if _, afterRename := next[change.Field]; afterRename || finding.HeadValid {
				continue
			}
		case contract.Removed, contract.Renamed, contract.PossibleRename:
			if !present {
				continue
			}
		case contract.Retyped, contract.Enum:
			if !present || finding.HeadValid {
				continue
			}
			fieldSchema, err := s.head.Validator(newOperation.Fields[change.Field].Pointer)
			if err != nil {
				return nil, err
			}
			if fieldSchema.Validate(value) == nil {
				continue
			}
		}
		finding.Changes = append(finding.Changes, change)
		switch change.Kind {
		case contract.Removed:
			delete(next, change.Field)
		case contract.Renamed:
			if existing, ok := ex.Body[change.Replacement]; ok && !reflect.DeepEqual(existing, value) {
				canRepair = false
				continue
			}
			next[change.Replacement] = value
			delete(next, change.Field)
		case contract.PossibleRename:
			canRepair = false
		default:
			if field := newOperation.Fields[change.Field]; field.HasSample {
				next[change.Field] = field.Sample
			} else {
				canRepair = false
			}
		}
	}
	if len(finding.Changes) == 0 {
		trace.Outcome = "up_to_date"
		return nil, nil
	}
	var result *edit
	if canRepair && newSchema.Validate(next) == nil {
		replacement, err := renderBody(ex, original, next)
		if err != nil {
			return nil, err
		}
		if replacement != "" {
			// Reparse exactly the bytes that will go back into Markdown.
			var checked map[string]any
			if contract.DecodeJSON(strings.NewReader(replacement), &checked) == nil && newSchema.Validate(checked) == nil {
				finding.Repair = "validated_patch"
				finding.RepairedBody = checked
				result = &edit{Start: ex.Start, End: ex.End, Replacement: replacement}
				s.report.Patched++
			}
		}
	}
	trace.Outcome = finding.Repair
	s.report.Findings = append(s.report.Findings, finding)
	return result, nil
}

func renderBody(ex document.Example, text string, body map[string]any) (string, error) {
	prior := text[ex.Start:ex.End]
	if ex.Shell || !strings.Contains(prior, "\n") {
		data, err := json.Marshal(body)
		if ex.Shell && strings.ContainsRune(string(data), '\'') {
			return "", nil // Do not break POSIX single-quoted arguments.
		}
		return string(data), err
	}
	lineStart := strings.LastIndex(text[:ex.Start], "\n") + 1
	indent := text[lineStart:ex.Start]
	data, err := json.MarshalIndent(body, indent, "  ")
	replacement := string(data)
	if strings.Contains(prior, "\r\n") {
		replacement = strings.ReplaceAll(replacement, "\n", "\r\n")
	}
	return replacement, err
}

func unifiedPatch(path, original string, edits []edit) (string, error) {
	updated, err := patch.Apply(original, edits)
	if err != nil {
		return "", err
	}
	return patch.Unified(path, original, updated)
}
