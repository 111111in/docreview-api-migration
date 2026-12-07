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

type Provider struct {
	GitHub string   `json:"github"`
	Repo   string   `json:"repo"`
	Spec   string   `json:"spec"`
	Docs   []string `json:"docs,omitempty"`
	Fetch  bool     `json:"fetch,omitempty"`
}

type Consumer struct {
	impact.Consumer
	GitHub string          `json:"github,omitempty"`
	Branch string          `json:"branch,omitempty"`
	Fetch  bool            `json:"fetch,omitempty"`
	Checks []RequiredCheck `json:"required_checks,omitempty"`
}

type RequiredCheck struct {
	Name string `json:"name"`
	App  string `json:"app"`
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
	file, err := os.Open(filename)
	if err != nil {
		return config, err
	}
	defer file.Close()
	const limit = 1 << 20
	if info, err := file.Stat(); err != nil {
		return config, err
	} else if info.Size() > limit {
		return config, fmt.Errorf("migration config exceeds %d bytes", limit)
	}
	decoder := json.NewDecoder(io.LimitReader(file, limit+1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return config, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return config, fmt.Errorf("unexpected data after migration config")
	}
	if err := config.validate(); err != nil {
		return config, err
	}
	dir, err := filepath.Abs(filepath.Dir(filename))
	if err != nil {
		return config, err
	}
	config.Provider.Repo = absolute(dir, config.Provider.Repo)
	for i := range config.Consumers {
		config.Consumers[i].Repo = absolute(dir, config.Consumers[i].Repo)
	}
	return config, nil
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
		seen[check] = true
	}
	return nil
}
