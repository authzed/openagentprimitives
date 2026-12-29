package desktopvm

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
)

//go:embed execution-images.lock.json
var preparedInputPolicy []byte

// PreparedCatalog describes host-trusted build output. Parsing validates its
// contract, not its origin: only the application bundle or explicit trusted
// preparation may supply these bytes. Callers may never supply this catalog.
// The loader must verify disk/worker bytes and the worker signature separately.
type PreparedCatalog struct {
	Schema                   int     `json:"schema"`
	Platform                 string  `json:"platform"`
	Format                   string  `json:"format"`
	ColdBootOnly             bool    `json:"coldBootOnly"`
	SHA256                   string  `json:"sha256"`
	WorkerSHA256             string  `json:"workerSHA256"`
	AgentSHA256              string  `json:"agentSHA256"`
	LockSHA256               string  `json:"lockSHA256"`
	RecipeSHA256             string  `json:"recipeSHA256"`
	ServiceSHA256            string  `json:"serviceSHA256"`
	StartupDiagnosticsSHA256 *string `json:"startupDiagnosticsSHA256,omitempty"`
	DiskBytes                int64   `json:"diskBytes"`
	Builder                  struct {
		ImageID          string `json:"imageID"`
		DockerfileSHA256 string `json:"dockerfileSHA256"`
	} `json:"builder"`
	Inputs []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		URL     string `json:"url"`
		SHA256  string `json:"sha256"`
	} `json:"inputs"`
	OfflineImages []struct {
		Role          string `json:"role"`
		Reference     string `json:"reference"`
		ImageID       string `json:"imageID"`
		Archive       string `json:"archive"`
		Alias         string `json:"alias"`
		IndexDigest   string `json:"indexDigest,omitempty"`
		ARM64Manifest string `json:"arm64Manifest,omitempty"`
	} `json:"offlineImages"`
	Verified struct {
		CanonicalWorkRoot              bool `json:"canonicalWorkRoot"`
		EmptyMachineID                 bool `json:"emptyMachineID"`
		NoCloudState                   bool `json:"noCloudState"`
		NoExternalNetworkConfiguration bool `json:"noExternalNetworkConfiguration"`
		NoRandomSeed                   bool `json:"noRandomSeed"`
		NoSSHKeys                      bool `json:"noSSHKeys"`
	} `json:"verified"`
	Profile struct {
		CPUs                 int   `json:"cpus"`
		MemoryBytes          int64 `json:"memoryBytes"`
		DiskBytes            int64 `json:"diskBytes"`
		Concurrency          int   `json:"concurrency"`
		MaxDurationSeconds   int   `json:"maxDurationSeconds"`
		MaxBufferedFileBytes int64 `json:"maxBufferedFileBytes"`
	} `json:"profile"`
}

// ParsePreparedCatalog enforces the supported offline-kind-v1 build contract.
// Raw images are not bit reproducible; identities come from trusted preparation,
// then remain pinned by the installation's exact manifest digest.
func ParsePreparedCatalog(data []byte) (PreparedCatalog, error) {
	var c PreparedCatalog
	if len(data) > 64<<10 {
		return c, fmt.Errorf("execution manifest exceeds limit")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return c, fmt.Errorf("trailing execution manifest data")
	}
	p := c.Profile
	if c.Schema != 1 || c.Platform != "linux/arm64" || c.Format != "raw" || !c.ColdBootOnly || c.DiskBytes != 12<<30 || p.CPUs != 2 || p.MemoryBytes != 3<<30 || p.DiskBytes != c.DiskBytes || p.Concurrency != 1 || p.MaxDurationSeconds != 600 || p.MaxBufferedFileBytes != 64<<20 {
		return c, fmt.Errorf("execution catalog does not match approved offline-kind-v1 profile")
	}
	for _, digest := range []string{c.SHA256, c.WorkerSHA256, c.AgentSHA256, c.LockSHA256, c.RecipeSHA256, c.ServiceSHA256, c.Builder.DockerfileSHA256} {
		if !digestPattern.MatchString(digest) {
			return c, fmt.Errorf("invalid execution build provenance digest")
		}
	}
	if c.StartupDiagnosticsSHA256 != nil && !digestPattern.MatchString(*c.StartupDiagnosticsSHA256) {
		return c, fmt.Errorf("invalid execution startup diagnostic provenance digest")
	}
	imageDigest := func(value string) bool {
		return strings.HasPrefix(value, "sha256:") && digestPattern.MatchString(strings.TrimPrefix(value, "sha256:"))
	}
	if !imageDigest(c.Builder.ImageID) {
		return c, fmt.Errorf("invalid execution builder identity")
	}
	v := c.Verified
	if !v.CanonicalWorkRoot || !v.EmptyMachineID || !v.NoCloudState || !v.NoExternalNetworkConfiguration || !v.NoRandomSeed || !v.NoSSHKeys {
		return c, fmt.Errorf("execution image sanitation not verified")
	}
	required := map[string]bool{"base.qcow2": false, "docker.tgz": false, "kind": false, "kubectl": false, "node.tar": false, "workload.tar": false}
	for _, input := range c.Inputs {
		present, known := required[input.Name]
		if !known || present || input.Version == "" || !digestPattern.MatchString(input.SHA256) {
			return c, fmt.Errorf("invalid execution input provenance")
		}
		required[input.Name] = true
	}
	for _, present := range required {
		if !present {
			return c, fmt.Errorf("missing execution input provenance")
		}
	}
	roles := map[string]bool{}
	for _, image := range c.OfflineImages {
		reference := strings.Split(image.Reference, "@")
		if (image.Role != "node" && image.Role != "workload") || roles[image.Role] || !required[image.Archive] || filepath.Base(image.Archive) != image.Archive || !imageDigest(image.ImageID) || len(reference) != 2 || reference[0] == "" || !imageDigest(reference[1]) || !strings.HasPrefix(image.Alias, "oap-offline/"+image.Role+":") || (image.IndexDigest != "" && !imageDigest(image.IndexDigest)) || (image.ARM64Manifest != "" && !imageDigest(image.ARM64Manifest)) {
			return c, fmt.Errorf("invalid offline image provenance")
		}
		roles[image.Role] = true
	}
	if len(roles) != 2 {
		return c, fmt.Errorf("missing offline image provenance")
	}
	var policy struct {
		Artifacts json.RawMessage `json:"artifacts"`
		Images    json.RawMessage `json:"images"`
		Profile   json.RawMessage `json:"profile"`
	}
	if err := json.Unmarshal(preparedInputPolicy, &policy); err != nil {
		return c, fmt.Errorf("embedded execution policy: %w", err)
	}
	expected := PreparedCatalog{}
	if err := json.Unmarshal(policy.Artifacts, &expected.Inputs); err != nil {
		return c, err
	}
	if err := json.Unmarshal(policy.Images, &expected.OfflineImages); err != nil {
		return c, err
	}
	if err := json.Unmarshal(policy.Profile, &expected.Profile); err != nil {
		return c, err
	}
	if c.LockSHA256 != fmt.Sprintf("%x", sha256.Sum256(preparedInputPolicy)) || !reflect.DeepEqual(c.Inputs, expected.Inputs) || !reflect.DeepEqual(c.OfflineImages, expected.OfflineImages) || c.Profile != expected.Profile {
		return c, fmt.Errorf("execution provenance differs from pinned input policy")
	}
	return c, nil
}
