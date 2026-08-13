package portability

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"

	"github.com/google/uuid"

	"apphive/internal/store"
)

// maxImportSize caps the export JSON payload (10 MB is far more than any
// realistic app-config export). Multipart form limits only constrain in-memory
// size — larger uploads spill to temp files, so ReadAll needs its own bound.
const maxImportSize = 10 << 20

// ParseExport reads and validates a JSON export from r without importing to the store.
func ParseExport(r io.Reader) (*ExportFile, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxImportSize+1))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if len(data) > maxImportSize {
		return nil, fmt.Errorf("export file exceeds %d bytes", maxImportSize)
	}
	var ef ExportFile
	if err := json.Unmarshal(data, &ef); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if ef.Version != exportVersion {
		return nil, fmt.Errorf("unsupported export version %d (expected %d)", ef.Version, exportVersion)
	}
	return &ef, nil
}

// ImportParsed restores apps from an already-parsed ExportFile. Apps with
// existing IDs are skipped. This is useful when you need to parse first
// (e.g. for validation) then import.
func ImportParsed(ef *ExportFile, s *store.AppStore) (*ImportResult, error) {
	result := &ImportResult{}
	for _, ea := range ef.Apps {
		// IDs become filesystem path segments (dataDir/apps/<id>/rootfs).
		// Reject anything that is not a canonical UUID to rule out path
		// traversal from a hostile export file.
		if _, err := uuid.Parse(ea.ID); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: invalid app ID %q, skipped", ea.Name, ea.ID))
			continue
		}
		existing, err := s.Get(ea.ID)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", ea.Name, err))
			continue
		}
		if existing != nil {
			result.Skipped++
			continue
		}
		app := exportedToApp(ea)
		if err := s.Create(app); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", ea.Name, err))
			continue
		}
		result.Restored++
	}
	return result, nil
}

// ImportResult summarises what happened during an import.
type ImportResult struct {
	Restored int
	Skipped  int
	Errors   []string
}

// Import reads a JSON export payload and restores apps into the store.
// Apps with the same ID are skipped.
func Import(r io.Reader, s *store.AppStore) (*ImportResult, error) {
	ef, err := ParseExport(r)
	if err != nil {
		return nil, err
	}
	return ImportParsed(ef, s)
}

// exportedToApp converts an ExportedApp to a store.App ready for creation.
func exportedToApp(ea ExportedApp) *store.App {
	app := &store.App{
		ID:         ea.ID,
		Name:       ea.Name,
		ImageRef:   ea.ImageRef,
		Entrypoint: ea.Entrypoint,
		Command:    ea.Command,
		WorkDir:    ea.WorkDir,
		// RootfsPath intentionally left empty — image must be re-pulled on new host.
		EnvVars:         ea.EnvVars,
		Status:          store.StatusStopped,
		AutoStart:       ea.AutoStart,
		ExposedPort:     ea.ExposedPort,
		HealthEndpoint:  normalizeHealthEndpoint(ea.HealthEndpoint),
		PruneAfterStart: ea.PruneAfterStart,
	}
	if app.Entrypoint == nil {
		app.Entrypoint = []string{}
	}
	if app.Command == nil {
		app.Command = []string{}
	}
	return app
}

// normalizeHealthEndpoint enforces the same root-relative health-path rules
// that the app form applies — a hostile export must not be able to point the
// background pinger at arbitrary hosts (SSRF). Invalid values are dropped;
// the app itself still imports fine.
func normalizeHealthEndpoint(ep string) string {
	sanitized := store.SanitizeHealthEndpoint(ep)
	if strings.TrimSpace(ep) != "" && sanitized == "" {
		log.Printf("import: dropped invalid health endpoint %q", ep)
	}
	return sanitized
}
