// Package migration runs persistent API migration jobs for registered repositories.
package migration

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"docreview/internal/impact"
)

type Config struct {
	Provider  Provider   `json:"provider"`
	Consumers []Consumer `json:"consumers"`
}

// Registry maps canonical GitHub repository names to their migration policies.
type Registry map[string]Config

type Provider struct {
	GitHub string   `json:"github"`
	Repo   string   `json:"repo"`
	Spec   string   `json:"spec"`
	Docs   []string `json:"docs,omitempty"`
	Fetch  bool     `json:"fetch,omitempty"`
}

type Consumer struct {
	impact.Consumer
	GitHub       string               `json:"github,omitempty"`
	Branch       string               `json:"branch,omitempty"`
	Fetch        bool                 `json:"fetch,omitempty"`
	Checks       []RequiredCheck      `json:"required_checks,omitempty"`
	BuildTargets []impact.BuildTarget `json:"build_targets,omitempty"`
}

type RequiredCheck struct {
	Name       string `json:"name"`
	App        string `json:"app"`
	WorkflowID int64  `json:"workflow_id,omitempty"`
}

var (
	slugPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
	namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	shaPattern  = regexp.MustCompile(`^[a-f0-9]{40}$`)
	idPattern   = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func validSlug(slug string) bool {
	_, repo, _ := strings.Cut(slug, "/")
	return slugPattern.MatchString(slug) && repo != "." && repo != ".."
}

func LoadConfig(filename string) (Config, error) {
	var config Config
	dir, err := readConfig(filename, &config)
	if err != nil {
		return config, err
	}
	err = config.loadPaths(dir)
	return config, err
}

func LoadRegistry(filename string) (Registry, error) {
	var document struct {
		Provider  *Provider  `json:"provider"`
		Consumers []Consumer `json:"consumers"`
		Services  []Config   `json:"services"`
	}
	dir, err := readConfig(filename, &document)
	if err != nil {
		return nil, err
	}
	configs := document.Services
	if configs == nil && document.Provider != nil {
		configs = []Config{{Provider: *document.Provider, Consumers: document.Consumers}}
	} else if configs != nil && (document.Provider != nil || document.Consumers != nil) {
		return nil, fmt.Errorf("use either services or a single provider and consumers")
	}
	if len(configs) == 0 {
		return nil, fmt.Errorf("at least one service is required")
	}
	registry := make(Registry, len(configs))
	for _, config := range configs {
		if err := config.loadPaths(dir); err != nil {
			return nil, fmt.Errorf("service %q: %w", config.Provider.GitHub, err)
		}
		key := strings.ToLower(config.Provider.GitHub)
		if _, exists := registry[key]; exists {
			return nil, fmt.Errorf("duplicate upstream %q", config.Provider.GitHub)
		}
		registry[key] = config
	}
	return registry, nil
}

func readConfig(filename string, destination any) (string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	defer file.Close()
	const limit = 1 << 20
	if info, err := file.Stat(); err != nil {
		return "", err
	} else if info.Size() > limit {
		return "", fmt.Errorf("migration config exceeds %d bytes", limit)
	}
	decoder := json.NewDecoder(io.LimitReader(file, limit+1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return "", err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return "", fmt.Errorf("unexpected data after migration config")
	}
	return filepath.Abs(filepath.Dir(filename))
}

func (c *Config) loadPaths(dir string) error {
	if err := c.validate(); err != nil {
		return err
	}
	c.Provider.Repo = absolute(dir, c.Provider.Repo)
	for i := range c.Consumers {
		c.Consumers[i].Repo = absolute(dir, c.Consumers[i].Repo)
	}
	return nil
}

func absolute(root, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(root, path)
}

func (c Config) validate() error {
	if !validSlug(c.Provider.GitHub) || c.Provider.Repo == "" || c.Provider.Spec == "" || len(c.Consumers) == 0 {
		return fmt.Errorf("provider github, repo, and spec plus at least one consumer are required")
	}
	if len(c.Consumers) > 32 {
		return fmt.Errorf("at most 32 consumers can be registered per upstream")
	}
	names := map[string]bool{"provider-docs": true}
	targets := make(map[string]bool)
	for _, target := range c.Consumers {
		name := strings.ToLower(target.Name)
		if !namePattern.MatchString(target.Name) || names[name] || target.Repo == "" ||
			len(target.Roots) == 0 || len(target.Hosts)+len(target.OriginParams) == 0 {
			return fmt.Errorf("invalid or duplicate consumer %q; repo, roots and service identity are required", target.Name)
		}
		names[name] = true
		switch {
		case target.GitHub == "":
			if target.Ref == "" || target.Branch != "" || target.Fetch || len(target.Checks) != 0 {
				return fmt.Errorf("local consumer %q requires ref and GitHub checks need a GitHub target", target.Name)
			}
		default:
			key := strings.ToLower(target.GitHub) + ":" + target.Branch
			if !validSlug(target.GitHub) || target.Branch == "" || targets[key] ||
				(target.Fetch && target.Ref != "") || (!target.Fetch && target.Ref == "") {
				return fmt.Errorf("consumer %q requires a unique github/branch and either fetch or a local ref", target.Name)
			}
			targets[key] = true
		}
		if err := validateChecks(target.Checks); err != nil {
			return fmt.Errorf("consumer %q: %w", target.Name, err)
		}
		if len(target.BuildTargets) > 8 {
			return fmt.Errorf("consumer %q has more than eight Go build targets", target.Name)
		}
		for _, build := range target.BuildTargets {
			if err := build.Validate(); err != nil {
				return fmt.Errorf("consumer %q: %w", target.Name, err)
			}
		}
	}
	return nil
}

func validateChecks(checks []RequiredCheck) error {
	if len(checks) > 12 {
		return fmt.Errorf("at most 12 required checks can be registered")
	}
	seen := make(map[RequiredCheck]bool)
	for _, check := range checks {
		if strings.TrimSpace(check.Name) == "" || len(check.Name) > 128 ||
			strings.ContainsAny(check.Name, "\r\n\t") || !namePattern.MatchString(check.App) || seen[check] {
			return fmt.Errorf("required checks need a unique name and GitHub App slug")
		}
		if strings.EqualFold(check.App, "github-actions") {
			if check.App != "github-actions" || check.WorkflowID <= 0 {
				return fmt.Errorf("GitHub Actions check %q requires a positive workflow_id and app github-actions", check.Name)
			}
		} else if check.WorkflowID != 0 {
			return fmt.Errorf("workflow_id is only supported for GitHub Actions checks")
		}
		seen[check] = true
	}
	return nil
}
