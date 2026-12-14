package migration

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

type WebhookKeys struct {
	repositories map[string][]byte
	localSecret  []byte
}

var envKey = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

func LoadWebhookKeys(path string, registry Registry, access Access) (WebhookKeys, error) {
	var config struct {
		Repositories map[string]string `json:"repositories"`
	}
	if _, err := readConfig(path, &config); err != nil {
		return WebhookKeys{}, fmt.Errorf("load webhook keys: %w", err)
	}
	allowed := make(map[string]bool)
	for provider, service := range registry {
		allowed[provider] = true
		for _, target := range service.Consumers {
			if target.GitHub != "" {
				allowed[strings.ToLower(target.GitHub)] = true
			}
		}
	}
	keys := WebhookKeys{repositories: make(map[string][]byte)}
	used := make(map[string]bool)
	for repository, variable := range config.Repositories {
		key := strings.ToLower(repository)
		if !allowed[key] || keys.repositories[key] != nil || !envKey.MatchString(variable) {
			return WebhookKeys{}, fmt.Errorf("invalid webhook key configuration for %q", repository)
		}
		secret := os.Getenv(variable)
		if len(secret) < 32 || used[secret] || access.SharesToken(secret) {
			return WebhookKeys{}, fmt.Errorf("webhook key for %q needs a unique random secret of at least 32 characters", repository)
		}
		used[secret] = true
		keys.repositories[key] = []byte(secret)
	}
	for provider := range registry {
		if len(keys.repositories[provider]) == 0 {
			return WebhookKeys{}, fmt.Errorf("missing webhook key for upstream %q", provider)
		}
	}
	return keys, nil
}

func LocalWebhookKey(secret string) WebhookKeys {
	return WebhookKeys{localSecret: []byte(secret)}
}

func (keys WebhookKeys) secret(repository string) []byte {
	if keys.repositories == nil {
		return keys.localSecret
	}
	return keys.repositories[strings.ToLower(repository)]
}
