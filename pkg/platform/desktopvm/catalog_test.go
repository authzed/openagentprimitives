package desktopvm

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPreparedCatalogAcceptsFreshTrustedBuild(t *testing.T) {
	data, err := os.ReadFile("testdata/catalog.json")
	require.NoError(t, err)
	catalog, err := ParsePreparedCatalog(data)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("a", 64), catalog.SHA256)
	require.Equal(t, strings.Repeat("b", 64), catalog.WorkerSHA256)
}

func TestPreparedCatalogRejectsInvalidProfileAndProvenance(t *testing.T) {
	data, err := os.ReadFile("testdata/catalog.json")
	require.NoError(t, err)
	for _, field := range []string{"sha256", "workerSHA256", "agentSHA256", "lockSHA256", "recipeSHA256", "serviceSHA256", "builder", "inputs", "offlineImages", "verified", "profile"} {
		t.Run(field, func(t *testing.T) {
			var value map[string]any
			require.NoError(t, json.Unmarshal(data, &value))
			delete(value, field)
			changed, err := json.Marshal(value)
			require.NoError(t, err)
			_, err = ParsePreparedCatalog(changed)
			require.Error(t, err)
		})
	}
}

func TestPreparedCatalogRejectsChangedPinnedInputs(t *testing.T) {
	data, err := os.ReadFile("testdata/catalog.json")
	require.NoError(t, err)
	for _, section := range []string{"inputs", "offlineImages"} {
		t.Run(section, func(t *testing.T) {
			var value map[string]any
			require.NoError(t, json.Unmarshal(data, &value))
			entries := value[section].([]any)
			item := entries[0].(map[string]any)
			if section == "inputs" {
				item["sha256"] = strings.Repeat("c", 64)
			} else {
				item["imageID"] = "sha256:" + strings.Repeat("c", 64)
			}
			changed, err := json.Marshal(value)
			require.NoError(t, err)
			_, err = ParsePreparedCatalog(changed)
			require.Error(t, err)
		})
	}
}

func TestPreparedCatalogRejectsLegacyWorkspaceEvidence(t *testing.T) {
	data, err := os.ReadFile("testdata/catalog.json")
	require.NoError(t, err)
	var value map[string]any
	require.NoError(t, json.Unmarshal(data, &value))
	delete(value["verified"].(map[string]any), "canonicalWorkRoot")
	legacy, err := json.Marshal(value)
	require.NoError(t, err)
	_, err = ParsePreparedCatalog(legacy)
	require.Error(t, err, "a legacy /workspace image must not be accepted as canonical /work")
}

// The optional diagnostic digest preserves old trusted catalogs without opening
// the strict schema or weakening any existing input/profile provenance.
func TestPreparedCatalogStartupDiagnosticsProvenance(t *testing.T) {
	data, err := os.ReadFile("testdata/catalog.json")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, key, value string
		fail             bool
	}{
		{"diagnostic digest", "startupDiagnosticsSHA256", strings.Repeat("d", 64), false},
		{"malformed digest", "startupDiagnosticsSHA256", "not-a-digest", true},
		{"empty digest", "startupDiagnosticsSHA256", "", true},
		{"unknown field", "arbitraryDiagnosticField", strings.Repeat("d", 64), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v map[string]any
			require.NoError(t, json.Unmarshal(data, &v))
			v[tc.key] = tc.value
			changed, err := json.Marshal(v)
			require.NoError(t, err)
			_, err = ParsePreparedCatalog(changed)
			if tc.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
