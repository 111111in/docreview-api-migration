// Package replay evaluates findings against annotated fixture or Git snapshots.
package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"docreview/internal/contract"
	"docreview/internal/review"
	"docreview/internal/source"
)

type Suite struct {
	Name  string `json:"name"`
	Cases []Case `json:"cases"`
}

type Case struct {
	Source   string            `json:"source,omitempty"`
	ID       string            `json:"id"`
	Note     string            `json:"note,omitempty"`
	Before   map[string]Schema `json:"before,omitempty"`
	After    map[string]Schema `json:"after,omitempty"`
	Docs     map[string]string `json:"docs,omitempty"`
	Git      *GitCase          `json:"git,omitempty"`
	Expected []Label           `json:"expected"`
}

type Schema struct {
	ID      string         `json:"id,omitempty"`
	Summary string         `json:"summary,omitempty"`
	Body    map[string]any `json:"body"`
}

type GitCase struct {
	Repo     string   `json:"repo"`
	Base     string   `json:"base"`
	Head     string   `json:"head"`
	Spec     string   `json:"spec"`
	DocRoots []string `json:"docs"`
}

type Label struct {
	ExpectedBody map[string]any `json:"expected_body,omitempty"`
	File         string         `json:"file"`
	Line         int            `json:"line"`
	Operation    string         `json:"operation"`
	Repair       bool           `json:"repair"`
}

func (l Label) key() string { return fmt.Sprintf("%s:%d %s", l.File, l.Line, l.Operation) }

type Result struct {
	Suite string    `json:"suite"`
	Cases int       `json:"cases"`
	Modes []Metrics `json:"modes"`
}

type Metrics struct {
	WrongRepairs    int          `json:"wrong_repairs"`
	ElapsedMS       int64        `json:"elapsed_ms"`
	Mode            string       `json:"mode"`
	TP              int          `json:"true_positives"`
	FP              int          `json:"false_positives"`
	FN              int          `json:"false_negatives"`
	Precision       *float64     `json:"precision"`
	Recall          *float64     `json:"recall"`
	F1              *float64     `json:"f1"`
	ExpectedRepairs int          `json:"expected_repairs"`
	CorrectRepairs  int          `json:"correct_repairs"`
	UnexpectedEdits int          `json:"unexpected_repairs"`
	ModelRequests   int          `json:"model_requests"`
	ModelWarnings   int          `json:"model_warnings"`
	Details         []CaseResult `json:"details"`
}

type CaseResult struct {
	WrongRepairs    []string       `json:"wrong_repairs,omitempty"`
	ModelTrace      []review.Trace `json:"model_trace,omitempty"`
	Source          string         `json:"source,omitempty"`
	ElapsedMS       int64          `json:"elapsed_ms"`
	Warnings        []string       `json:"warnings,omitempty"`
	ID              string         `json:"id"`
	Note            string         `json:"note,omitempty"`
	FalsePositives  []string       `json:"false_positives,omitempty"`
	FalseNegatives  []string       `json:"false_negatives,omitempty"`
	MissedRepairs   []string       `json:"missed_repairs,omitempty"`
	UnexpectedEdits []string       `json:"unexpected_repairs,omitempty"`
	MissedTrace     []review.Trace `json:"missed_trace,omitempty"`
}

func Load(name string) (*Suite, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const maxSuiteSize = 8 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxSuiteSize+1))
	if err != nil || len(data) > maxSuiteSize {
		return nil, fmt.Errorf("could not read bounded replay suite")
	}
	var suite Suite
	if err := contract.DecodeJSON(bytes.NewReader(data), &suite); err != nil {
		return nil, fmt.Errorf("parse replay suite: %w", err)
	}
	if len(suite.Cases) == 0 {
		return nil, fmt.Errorf("replay suite has no cases")
	}
	seen := make(map[string]bool)
	for _, entry := range suite.Cases {
		if entry.ID == "" || seen[entry.ID] || entry.Expected == nil {
			return nil, fmt.Errorf("missing or repeated case ID/labels in %q", entry.ID)
		}
		seen[entry.ID] = true
		labels := make(map[string]bool)
		for _, label := range entry.Expected {
			if label.File == "" || label.Line < 1 || label.Operation == "" || labels[label.key()] {
				return nil, fmt.Errorf("invalid or repeated label in %q: %s", entry.ID, label.key())
			}
			if label.ExpectedBody != nil && !label.Repair {
				return nil, fmt.Errorf("%q labels a repaired body without expecting a repair: %s", entry.ID, label.key())
			}
			labels[label.key()] = true
		}
	}
	return &suite, nil
}

func Run(ctx context.Context, suite *Suite, basePath string, options []review.Options) (*Result, error) {
	result := &Result{Suite: suite.Name, Cases: len(suite.Cases)}
	for _, opts := range options {
		started := time.Now()
		metrics := Metrics{Mode: opts.Mode}
		for _, entry := range suite.Cases {
			startedCase := time.Now()
			report, err := runCase(ctx, entry, basePath, opts)
			if err != nil {
				return nil, fmt.Errorf("case %s (%s): %w", entry.ID, opts.Mode, err)
			}
			metrics.record(entry, report, time.Since(startedCase))
		}
		metrics.Precision = ratio(metrics.TP, metrics.TP+metrics.FP)
		metrics.Recall = ratio(metrics.TP, metrics.TP+metrics.FN)
		metrics.F1 = ratio(2*metrics.TP, 2*metrics.TP+metrics.FP+metrics.FN)
		metrics.ElapsedMS = time.Since(started).Milliseconds()
		result.Modes = append(result.Modes, metrics)
	}
	return result, nil
}

func ratio(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	value := float64(n) / float64(d)
	return &value
}

func (m *Metrics) record(entry Case, report *review.Report, duration time.Duration) {
	detail := CaseResult{ID: entry.ID, Note: entry.Note, Source: entry.Source, ElapsedMS: duration.Milliseconds(), Warnings: report.Warnings}
	m.ModelRequests += report.ModelCalls
	m.ModelWarnings += len(report.Warnings)
	for _, trace := range report.Trace {
		if trace.Outcome == "model_tool" || trace.Outcome == "model_unavailable" || len(trace.Tools) > 0 {
			detail.ModelTrace = append(detail.ModelTrace, trace)
		}
	}
	actual := make(map[string]review.Finding)
	for _, f := range report.Findings {
		actual[(Label{File: f.File, Line: f.Line, Operation: f.Operation}).key()] = f
	}
	for _, label := range entry.Expected {
		key := label.key()
		finding, ok := actual[key]
		patched := finding.RepairedBody != nil
		if ok {
			m.TP++
			delete(actual, key)
		} else {
			m.FN++
			detail.FalseNegatives = append(detail.FalseNegatives, key)
			for _, trace := range report.Trace {
				if trace.File == label.File && trace.Line == label.Line {
					detail.MissedTrace = append(detail.MissedTrace, trace)
				}
			}
		}
		if label.Repair {
			m.ExpectedRepairs++
			switch {
			case !patched:
				detail.MissedRepairs = append(detail.MissedRepairs, key)
			case label.ExpectedBody != nil && !reflect.DeepEqual(label.ExpectedBody, finding.RepairedBody):
				m.WrongRepairs++
				detail.WrongRepairs = append(detail.WrongRepairs, key)
			default:
				m.CorrectRepairs++
			}
		} else if patched {
			m.UnexpectedEdits++
			detail.UnexpectedEdits = append(detail.UnexpectedEdits, key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(actual)) {
		m.FP++
		detail.FalsePositives = append(detail.FalsePositives, key)
		if actual[key].RepairedBody != nil {
			m.UnexpectedEdits++
			detail.UnexpectedEdits = append(detail.UnexpectedEdits, key)
		}
	}
	m.Details = append(m.Details, detail)
}

func runCase(ctx context.Context, entry Case, basePath string, opts review.Options) (*review.Report, error) {
	if data := entry.Git; data != nil {
		repo := data.Repo
		if !filepath.IsAbs(repo) {
			repo = filepath.Join(basePath, repo)
		}
		base, err := source.OpenGit(ctx, repo, data.Base)
		if err != nil {
			return nil, err
		}
		head, err := source.OpenGit(ctx, repo, data.Head)
		if err != nil {
			return nil, err
		}
		base, err = base.MergeBase(head)
		if err != nil {
			return nil, err
		}
		opts.Spec, opts.DocRoots = data.Spec, data.DocRoots
		return review.Run(ctx, base, head, opts)
	}
	before, err := fixture(entry.Before, nil)
	if err != nil {
		return nil, err
	}
	after, err := fixture(entry.After, entry.Docs)
	if err != nil {
		return nil, err
	}
	opts.Spec, opts.DocRoots = "openapi.json", []string{"."}
	return review.Run(ctx, before, after, opts)
}

type memory map[string]string

func (m memory) Read(name string) ([]byte, error) {
	file, ok := m[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(file), nil
}

func (m memory) Markdown(_ []string) ([]string, error) {
	var files []string
	for _, file := range slices.Sorted(maps.Keys(m)) {
		if strings.HasSuffix(file, ".md") {
			files = append(files, file)
		}
	}
	return files, nil
}

func fixture(schemas map[string]Schema, docs map[string]string) (memory, error) {
	paths := make(map[string]map[string]any)
	for key, op := range schemas {
		method, route, ok := strings.Cut(key, " ")
		if !ok || method == "" || !strings.HasPrefix(route, "/") || op.Body == nil {
			return nil, fmt.Errorf("invalid fixture operation %q", key)
		}
		if paths[route] == nil {
			paths[route] = make(map[string]any)
		}
		paths[route][strings.ToLower(method)] = map[string]any{
			"operationId": op.ID, "summary": op.Summary,
			"requestBody": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": op.Body}}},
		}
	}
	raw, err := json.Marshal(map[string]any{"openapi": "3.1.0", "paths": paths})
	if err != nil {
		return nil, err
	}
	out := memory{"openapi.json": string(raw)}
	for name, text := range docs {
		if !fs.ValidPath(name) || !strings.HasSuffix(name, ".md") || strings.ContainsAny(name, "\\:\r\n\t") {
			return nil, fmt.Errorf("invalid fixture file %q", name)
		}
		out[name] = text
	}
	return out, nil
}

func (r *Result) Markdown() string {
	var out strings.Builder
	fmt.Fprintf(&out, "# API 文档审查评测\n\n%s，共 %d 个场景。\n\n", r.Suite, r.Cases)
	fmt.Fprintln(&out, "| 模式 | TP | FP | FN | 查准率 | 查全率 | F1 | 正确修复 | 内容错误 | 意外补丁 | 模型请求 | 模型异常 | 耗时 (ms) |")
	fmt.Fprintln(&out, "|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|")
	for _, mode := range r.Modes {
		fmt.Fprintf(&out, "| %s | %d | %d | %d | %s | %s | %s | %d/%d | %d | %d | %d | %d | %d |\n",
			mode.Mode, mode.TP, mode.FP, mode.FN, percentage(mode.Precision), percentage(mode.Recall), percentage(mode.F1),
			mode.CorrectRepairs, mode.ExpectedRepairs, mode.WrongRepairs, mode.UnexpectedEdits, mode.ModelRequests, mode.ModelWarnings, mode.ElapsedMS)
	}
	for _, mode := range r.Modes {
		fmt.Fprintf(&out, "\n## %s 失配案例\n\n", mode.Mode)
		for _, c := range mode.Details {
			if len(c.FalsePositives)+len(c.FalseNegatives)+len(c.MissedRepairs)+len(c.WrongRepairs)+len(c.UnexpectedEdits) == 0 {
				continue
			}
			fmt.Fprintf(&out, "- %s", c.ID)
			for _, item := range []struct {
				name   string
				labels []string
			}{{"误报", c.FalsePositives}, {"漏报", c.FalseNegatives}, {"缺少补丁", c.MissedRepairs}, {"修复内容错误", c.WrongRepairs}, {"意外补丁", c.UnexpectedEdits}} {
				if len(item.labels) > 0 {
					fmt.Fprintf(&out, " · %s %s", item.name, strings.Join(item.labels, "；"))
				}
			}
			fmt.Fprintln(&out)
			for _, trace := range c.MissedTrace {
				if len(trace.References) > 0 {
					var references []string
					for _, ref := range trace.References {
						references = append(references, fmt.Sprintf("%s（%s:%d）", ref.Operation, ref.File, ref.Line))
					}
					fmt.Fprintf(&out, "  - %s:%d 引用 %s\n", trace.File, trace.Line, strings.Join(references, "；"))
				}
				if len(trace.Candidates) == 0 {
					continue
				}
				var candidates []string
				for _, candidate := range trace.Candidates {
					candidates = append(candidates, fmt.Sprintf("%s（%d 分）", candidate.Key, candidate.Score))
				}
				fmt.Fprintf(&out, "  - %s:%d 候选 %s\n", trace.File, trace.Line, strings.Join(candidates, "；"))
			}
		}
	}
	for _, mode := range r.Modes {
		if mode.ModelRequests == 0 {
			continue
		}
		fmt.Fprint(&out, "\n## 模型工具调用\n\n")
		for _, detail := range mode.Details {
			for _, call := range detail.ModelTrace {
				fmt.Fprintf(&out, "- %s · %s · %s · %s\n", detail.ID, call.Outcome, call.Operation, strings.Join(call.Tools, " → "))
			}
			for _, warning := range detail.Warnings {
				fmt.Fprintf(&out, "- %s · %s\n", detail.ID, warning)
			}
		}
	}
	return out.String()
}

func percentage(value *float64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", *value*100)
}
