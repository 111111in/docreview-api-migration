package migration

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var errPolicyChanged = fmt.Errorf("repository policy changed or was revoked: %w", errConflict)

func policyVersion(config Config) (string, error) {
	data, err := json.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("encode repository policy: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func snapshotPolicy(m *Migration) Config {
	config := Config{Provider: m.Provider}
	for _, job := range m.Jobs {
		if job.Target != nil {
			config.Consumers = append(config.Consumers, *job.Target)
		}
	}
	return config
}

func (w *Worker) checkPolicy(m *Migration) error {
	if w.registry == nil {
		return nil
	}
	current, exists := w.registry[strings.ToLower(m.Pull.Repository)]
	if !exists {
		return errPolicyChanged
	}
	version, err := policyVersion(current)
	if err != nil {
		return err
	}
	stored, err := policyVersion(snapshotPolicy(m))
	if err != nil {
		return err
	}
	if stored != version || m.Pull.PolicyVersion != "" && m.Pull.PolicyVersion != version {
		return errPolicyChanged
	}
	return nil
}

// Keep old IDs usable while their original policy remains authorized. A changed
// policy gets a distinct snapshot, even if the upstream commit pair is unchanged.
func (h handler) bindPolicy(p Pull, config Config) (Pull, error) {
	if h.worker.registry == nil {
		return p, nil
	}
	if old, err := h.worker.store.get(p.id()); err == nil {
		if h.worker.checkPolicy(old) == nil {
			return p, nil
		}
	} else if !errors.Is(err, errNotFound) {
		return p, err
	}
	version, err := policyVersion(config)
	p.PolicyVersion = version
	return p, err
}
