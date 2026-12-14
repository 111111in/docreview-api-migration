package migration

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Leave room for evidence projection and state changes after an artifact write.
const maxPersistedSnapshot = 16 << 20
const maxJobArtifact = 4 << 20
const maxStoredEvidence = int64(4) << 30

var errInvalidSnapshot = errors.New("migration contains data unsupported by its storage backend")
var errEvidenceStorageFull = errors.New("migration evidence storage quota exceeded")

func marshalSnapshot(m *Migration) ([]byte, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidSnapshot, err)
	}
	if len(data) > maxPersistedSnapshot {
		return nil, errSnapshotTooLarge
	}
	return data, nil
}

func permanentSnapshotError(err error) bool {
	return errors.Is(err, errInvalidSnapshot) || errors.Is(err, errSnapshotTooLarge) || errors.Is(err, errEvidenceStorageFull)
}

func snapshotEvidenceBytes(m *Migration) (int64, error) {
	var size int64
	for _, job := range m.Jobs {
		size += int64(len(job.Patch)) + int64(len(job.Report))
	}
	if m.Retirement != nil && m.Retirement.Report != nil {
		data, err := json.Marshal(m.Retirement.Report)
		if err != nil {
			return 0, err
		}
		size += int64(len(data))
	}
	return size, nil
}
