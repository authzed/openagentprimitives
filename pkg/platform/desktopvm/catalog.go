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
	PolicySHA256             string  `json:"policySHA256,omitempty"`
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
	PreparedAssets []struct {
		Name      string `json:"name"`
		SHA256    string `json:"sha256"`
		SizeBytes int64  `json:"sizeBytes"`
	} `json:"preparedAssets,omitempty"`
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
	return parsePreparedCatalog(data, nil)
}

// ParsePreparedCatalogWithPolicy accepts an explicitly bundled prepared
// profile. The policy is host installation input and must never come from an
// AgentClass, ToolCall, or guest. The manifest pins its exact bytes.
func ParsePreparedCatalogWithPolicy(data, policy []byte) (PreparedCatalog, error) {
	return parsePreparedCatalog(data, policy)
}

func parsePreparedCatalog(data, policyBytes []byte) (PreparedCatalog, error) {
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
	baseProfile := c.Schema == 1 && len(policyBytes) == 0 && c.PolicySHA256 == "" && len(c.PreparedAssets) == 0 && c.DiskBytes == 12<<30 && p.CPUs == 2 && p.MemoryBytes == 3<<30 && p.MaxDurationSeconds == 600
	preparedProfile := c.Schema == 2 && len(policyBytes) > 0 && len(policyBytes) <= 64<<10 && c.DiskBytes == 64<<30 && p.CPUs == 8 && p.MemoryBytes == 24<<30 && p.MaxDurationSeconds == 3600
	if (!baseProfile && !preparedProfile) || c.Platform != "linux/arm64" || c.Format != "raw" || !c.ColdBootOnly || p.DiskBytes != c.DiskBytes || p.Concurrency != 1 || p.MaxBufferedFileBytes != 64<<20 {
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
	if preparedProfile {
		if !digestPattern.MatchString(c.PolicySHA256) || c.PolicySHA256 != fmt.Sprintf("%x", sha256.Sum256(policyBytes)) || len(c.PreparedAssets) == 0 || len(c.PreparedAssets) > 256 {
			return c, fmt.Errorf("invalid prepared policy provenance")
		}
		var policy struct {
			Schema    int             `json:"schema"`
			Profile   string          `json:"profile"`
			Resources json.RawMessage `json:"resources"`
			Assets    json.RawMessage `json:"assets"`
		}
		if err := strictJSON(bytes.NewReader(policyBytes), &policy); err != nil || policy.Schema != 1 || policy.Profile != "offline-prepared-v1" {
			return c, fmt.Errorf("invalid prepared policy")
		}
		var resourceMap map[string]json.RawMessage
		var manifestResourceMap map[string]json.RawMessage
		manifestResources, _ := json.Marshal(c.Profile)
		if json.Unmarshal(policy.Resources, &resourceMap) != nil || json.Unmarshal(manifestResources, &manifestResourceMap) != nil || !reflect.DeepEqual(resourceMap, manifestResourceMap) {
			return c, fmt.Errorf("prepared resources differ from manifest")
		}
		expectedAssets := c.PreparedAssets[:0:0]
		if err := json.Unmarshal(policy.Assets, &expectedAssets); err != nil || !reflect.DeepEqual(expectedAssets, c.PreparedAssets) {
			return c, fmt.Errorf("prepared assets differ from manifest")
		}
		seen := map[string]bool{}
		for _, asset := range c.PreparedAssets {
			if asset.Name == "" || filepath.Base(asset.Name) != asset.Name || seen[asset.Name] || !digestPattern.MatchString(asset.SHA256) || asset.SizeBytes <= 0 || asset.SizeBytes > 32<<30 {
				return c, fmt.Errorf("invalid prepared asset")
			}
			seen[asset.Name] = true
		}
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
	if c.LockSHA256 != fmt.Sprintf("%x", sha256.Sum256(preparedInputPolicy)) || !reflect.DeepEqual(c.Inputs, expected.Inputs) || !reflect.DeepEqual(c.OfflineImages, expected.OfflineImages) || (baseProfile && c.Profile != expected.Profile) {
		return c, fmt.Errorf("execution provenance differs from pinned input policy")
	}
	return c, nil
}
