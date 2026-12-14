// Package impact connects OpenAPI changes to registered downstream Go requests.
package impact

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/build"
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"docreview/internal/contract"
	"docreview/internal/review"
	"docreview/internal/source"
)

type Config struct {
	Provider  Provider   `json:"provider"`
	Consumers []Consumer `json:"consumers"`
}

type Provider struct {
	Repo    string   `json:"repo,omitempty"`
	Base    string   `json:"base,omitempty"`
	Head    string   `json:"head,omitempty"`
	BaseDir string   `json:"base_dir,omitempty"`
	HeadDir string   `json:"head_dir,omitempty"`
	Spec    string   `json:"spec"`
	Docs    []string `json:"docs,omitempty"`
}

type Consumer struct {
	Name         string   `json:"name"`
	Repo         string   `json:"repo"`
	Ref          string   `json:"ref,omitempty"`
	Roots        []string `json:"roots"`
	Hosts        []string `json:"hosts,omitempty"`
	OriginParams []string `json:"origin_parameters,omitempty"`
}

type Report struct {
	UnverifiedOperations []string          `json:"unverified_operations,omitempty"`
	Spec                 string            `json:"spec"`
	Base                 string            `json:"base"`
	Head                 string            `json:"head"`
	Changes              []contract.Change `json:"changes"`
	Documentation        *review.Report    `json:"documentation,omitempty"`
	Consumers            []ConsumerReport  `json:"consumers"`
}

type ConsumerReport struct {
	Name              string         `json:"name"`
	Revision          string         `json:"revision"`
	Files             int            `json:"files_scanned"`
	Requests          int            `json:"matched_requests"`
	ChangedRequests   int            `json:"requests_to_changed_operations,omitempty"`
	MatchedOperations map[string]int `json:"-"`
	Findings          []Finding      `json:"findings"`
	Warnings          []string       `json:"warnings,omitempty"`
	Patch             string         `json:"-"`
}

type BuildTarget struct {
	GOOS   string   `json:"goos"`
	GOARCH string   `json:"goarch"`
	Tags   []string `json:"tags,omitempty"`
	CGO    bool     `json:"cgo,omitempty"`
}

var buildTag = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

func (target BuildTarget) Validate() error {
	const systems = "aix android darwin dragonfly freebsd illumos ios js linux netbsd openbsd plan9 solaris wasip1 windows"
	if !slices.Contains(strings.Fields(systems), target.GOOS) || types.SizesFor("gc", target.GOARCH) == nil || len(target.Tags) > 16 {
		return fmt.Errorf("invalid Go build target %s/%s", target.GOOS, target.GOARCH)
	}
	for _, tag := range target.Tags {
		if len(tag) > 64 || !buildTag.MatchString(tag) {
			return fmt.Errorf("invalid Go build tag %q", tag)
		}
	}
	return nil
}

type Finding struct {
	File      string            `json:"file"`
	Line      int               `json:"line"`
	Operation string            `json:"operation"`
	Status    string            `json:"status"`
	Evidence  string            `json:"evidence"`
	Changes   []contract.Change `json:"changes"`
}

const (
	PatchReady = "patch_ready"
	Manual     = "manual_review"
)

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func Load(name string) (*Config, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const maxConfig = 1 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxConfig+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxConfig {
		return nil, fmt.Errorf("impact configuration exceeds %d bytes", maxConfig)
	}
	var config Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&config); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("unexpected data after impact configuration")
	}
	root := filepath.Dir(name)
	config.Provider.Repo = resolve(root, config.Provider.Repo)
	config.Provider.BaseDir = resolve(root, config.Provider.BaseDir)
	config.Provider.HeadDir = resolve(root, config.Provider.HeadDir)
	for i := range config.Consumers {
		config.Consumers[i].Repo = resolve(root, config.Consumers[i].Repo)
	}
	return &config, nil
}

func resolve(base, name string) string {
	if name == "" || filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(base, name)
}

func (c Config) validate() error {
	if c.Provider.Spec == "" || len(c.Consumers) == 0 {
		return fmt.Errorf("provider.spec and at least one consumer are required")
	}
	if err := c.Provider.validate(); err != nil {
		return err
	}
	names := make(map[string]bool)
	for _, consumer := range c.Consumers {
		name := strings.ToLower(consumer.Name)
		if names[name] {
			return fmt.Errorf("duplicate consumer %q", consumer.Name)
		}
		if err := consumer.validate(); err != nil {
			return err
		}
		names[name] = true
	}
	return nil
}

func (p Provider) validate() error {
	if p.Spec == "" {
		return fmt.Errorf("provider.spec is required")
	}
	if p.Repo != "" {
		if p.Base == "" || p.Head == "" || p.BaseDir != "" || p.HeadDir != "" {
			return fmt.Errorf("Git provider requires repo, base and head")
		}
	} else if p.BaseDir == "" || p.HeadDir == "" || p.Base != "" || p.Head != "" {
		return fmt.Errorf("directory provider requires base_dir and head_dir")
	}
	return nil
}

func (c Consumer) validate() error {
	if !safeName.MatchString(c.Name) || c.Repo == "" || len(c.Roots) == 0 {
		return fmt.Errorf("invalid consumer %q; repo and roots are required", c.Name)
	}
	if len(c.Hosts)+len(c.OriginParams) == 0 {
		return fmt.Errorf("consumer %q needs hosts or origin_parameters", c.Name)
	}
	for _, host := range c.Hosts {
		if host == "" || strings.ContainsAny(host, "/@?#\\ \t\r\n") {
			return fmt.Errorf("consumer %q has invalid host %q", c.Name, host)
		}
	}
	for _, name := range c.OriginParams {
		if !token.IsIdentifier(name) || name == "_" {
			return fmt.Errorf("consumer %q has invalid origin parameter %q", c.Name, name)
		}
	}
	return nil
}

type closer func()

func openProvider(ctx context.Context, p Provider) (base, head source.Snapshot, refs [2]string, close closer, err error) {
	close = func() {}
	if p.Repo != "" {
		before, e := source.OpenGit(ctx, p.Repo, p.Base)
		if e != nil {
			return nil, nil, refs, close, e
		}
		after, e := source.OpenGit(ctx, p.Repo, p.Head)
		if e != nil {
			return nil, nil, refs, close, e
		}
		before, e = before.MergeBase(after)
		if e != nil {
			return nil, nil, refs, close, e
		}
		return before, after, [2]string{before.Revision(), after.Revision()}, close, nil
	}
	before, err := source.OpenDirectory(p.BaseDir)
	if err != nil {
		return nil, nil, refs, close, err
	}
	after, err := source.OpenDirectory(p.HeadDir)
	if err != nil {
		before.Close()
		return nil, nil, refs, close, err
	}
	return before, after, [2]string{p.BaseDir, p.HeadDir}, func() { before.Close(); after.Close() }, nil
}

type goSnapshot interface {
	Read(string) ([]byte, error)
	Go([]string) ([]string, error)
}

func openConsumer(ctx context.Context, c Consumer) (goSnapshot, string, closer, error) {
	if c.Ref != "" {
		snapshot, err := source.OpenGit(ctx, c.Repo, c.Ref)
		if err != nil {
			return nil, "", func() {}, err
		}
		return snapshot, snapshot.Revision(), func() {}, nil
	}
	snapshot, err := source.OpenDirectory(c.Repo)
	return snapshot, c.Repo, func() {
		if snapshot != nil {
			snapshot.Close()
		}
	}, err
}

func Run(ctx context.Context, c Config) (*Report, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	scanner, err := Prepare(ctx, c.Provider, nil)
	if err != nil {
		return nil, err
	}
	for _, target := range c.Consumers {
		consumer, err := scanner.Scan(ctx, target)
		if err != nil {
			return nil, fmt.Errorf("consumer %s: %w", target.Name, err)
		}
		scanner.Report.Consumers = append(scanner.Report.Consumers, consumer)
	}
	return &scanner.Report, nil
}

// Scanner reuses a provider comparison and standard library importer across consumers.
// Scan is called sequentially because the importer caches packages.
type Scanner struct {
	Report   Report
	next     *contract.Document
	changes  map[string][]contract.Change
	standard types.Importer
}

func Prepare(ctx context.Context, provider Provider, keep func(contract.Change) bool) (*Scanner, error) {
	if err := provider.validate(); err != nil {
		return nil, err
	}
	before, after, refs, close, err := openProvider(ctx, provider)
	if err != nil {
		return nil, fmt.Errorf("open provider: %w", err)
	}
	defer close()
	load := func(s source.Snapshot) (*contract.Document, error) {
		data, err := s.Read(provider.Spec)
		if err != nil {
			return nil, err
		}
		return contract.Parse(ctx, data)
	}
	old, err := load(before)
	if err != nil {
		return nil, fmt.Errorf("read base contract: %w", err)
	}
	next, err := load(after)
	if err != nil {
		return nil, fmt.Errorf("read head contract: %w", err)
	}
	changes, err := contract.Compare(ctx, old, next)
	if err != nil {
		return nil, err
	}
	report := Report{Spec: provider.Spec, Base: refs[0], Head: refs[1], Changes: []contract.Change{}}
	report.UnverifiedOperations = contract.UnverifiedRetirements(old, next)
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		if keep != nil {
			changes[key] = slices.DeleteFunc(changes[key], func(change contract.Change) bool { return !keep(change) })
			if len(changes[key]) == 0 {
				delete(changes, key)
				continue
			}
		}
		report.Changes = append(report.Changes, changes[key]...)
	}
	if len(provider.Docs) != 0 {
		report.Documentation, err = review.Run(ctx, before, after, review.Options{
			Spec: provider.Spec, DocRoots: provider.Docs, Mode: review.Links,
		})
		if err != nil {
			return nil, fmt.Errorf("review provider documentation: %w", err)
		}
	}
	return &Scanner{Report: report, next: next, changes: changes,
		standard: importer.ForCompiler(token.NewFileSet(), "source", nil)}, nil
}

func (s *Scanner) Scan(ctx context.Context, c Consumer) (ConsumerReport, error) {
	buildContext := build.Default
	buildContext.CgoEnabled = false
	return s.scan(ctx, c, buildContext, true)
}

func (s *Scanner) ScanBuild(ctx context.Context, c Consumer, target BuildTarget) (ConsumerReport, error) {
	if err := target.Validate(); err != nil {
		return ConsumerReport{}, err
	}
	buildContext := build.Default
	buildContext.GOOS, buildContext.GOARCH = target.GOOS, target.GOARCH
	buildContext.BuildTags, buildContext.ToolTags = target.Tags, nil
	buildContext.CgoEnabled = target.CGO
	return s.scan(ctx, c, buildContext, false)
}

func (s *Scanner) scan(ctx context.Context, c Consumer, buildContext build.Context, generatePatch bool) (ConsumerReport, error) {
	if err := ctx.Err(); err != nil {
		return ConsumerReport{}, err
	}
	if err := c.validate(); err != nil {
		return ConsumerReport{}, err
	}
	tree, ref, close, err := openConsumer(ctx, c)
	defer close()
	result := ConsumerReport{Name: c.Name, Revision: ref, Findings: []Finding{}}
	if err != nil || len(s.changes) == 0 {
		return result, err
	}
	return scan(ctx, c, tree, s.standard, s.next, s.changes, result, buildContext, generatePatch)
}
