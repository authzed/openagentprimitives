//go:build mage

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/magefile/mage/sh"
)

const executionCache = desktopCacheDir + "/execution"
const executionOutput = desktopOutDir + "/execution"
const executionLockPath = "pkg/platform/desktopvm/execution-images.lock.json"

type executionArtifact struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
}
type executionImage struct {
	Role      string `json:"role"`
	Reference string `json:"reference"`
	ImageID   string `json:"imageID"`
	Archive   string `json:"archive"`
	Alias     string `json:"alias"`
}
type executionLock struct {
	Schema    int                 `json:"schema"`
	Platform  string              `json:"platform"`
	Artifacts []executionArtifact `json:"artifacts"`
	Images    []executionImage    `json:"images"`
}

func executionReadLock() (executionLock, error) {
	var lock executionLock
	b, err := os.ReadFile(executionLockPath)
	if err != nil {
		return lock, err
	}
	if err = json.Unmarshal(b, &lock); err != nil {
		return lock, err
	}
	if lock.Schema != 1 || lock.Platform != "linux/arm64" {
		return lock, errors.New("unsupported execution image lock")
	}
	sha := regexp.MustCompile(`^[a-f0-9]{64}$`)
	seen := map[string]bool{}
	for _, a := range lock.Artifacts {
		if a.Name == "" || filepath.Base(a.Name) != a.Name || strings.ContainsAny(a.Name, ",\\") || !sha.MatchString(a.SHA256) || a.Version == "" || seen[a.Name] {
			return lock, fmt.Errorf("invalid offline artifact %q", a.Name)
		}
		seen[a.Name] = true
	}
	for _, name := range []string{"base.qcow2", "docker.tgz", "kind", "kubectl", "node.tar", "workload.tar"} {
		if !seen[name] {
			return lock, fmt.Errorf("missing offline artifact declaration %s", name)
		}
	}
	if len(lock.Images) != 2 {
		return lock, errors.New("expected declared node and workload images")
	}
	roles := map[string]bool{}
	for _, image := range lock.Images {
		if !seen[image.Archive] || !sha.MatchString(strings.TrimPrefix(image.ImageID, "sha256:")) || !strings.HasPrefix(image.ImageID, "sha256:") || !regexp.MustCompile(`^[a-z0-9./:_-]+@sha256:[a-f0-9]{64}$`).MatchString(image.Reference) || !regexp.MustCompile(`^oap-offline/[a-z0-9_.:-]+$`).MatchString(image.Alias) || roles[image.Role] {
			return lock, fmt.Errorf("invalid offline image %q", image.Reference)
		}
		roles[image.Role] = true
	}
	if !roles["node"] || !roles["workload"] {
		return lock, errors.New("missing offline image role")
	}
	return lock, nil
}
func executionHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, f)
	if err = errors.Join(copyErr, f.Close()); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func executionVerify(path, want string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("offline input is not a regular file: %s", path)
	}
	got, err := executionHash(path)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("offline input digest mismatch %s: expected sha256:%s, got sha256:%s", path, want, got)
	}
	return nil
}

// executionDocker gives public preparation its own empty credential config.
// The daemon endpoint is discovered without copying the user's Docker config.
func executionDocker() ([]string, func() error, error) {
	endpoint := os.Getenv("DOCKER_HOST")
	if endpoint == "" {
		output, err := exec.Command("docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
		if err != nil {
			return nil, nil, err
		}
		endpoint = strings.TrimSpace(string(output))
	}
	if !strings.HasPrefix(endpoint, "unix://") {
		return nil, nil, errors.New("execution image preparation requires a local Docker daemon")
	}
	dir, err := os.MkdirTemp("", "oap-execution-docker-")
	if err != nil {
		return nil, nil, err
	}
	return []string{"--config", dir, "--host", endpoint}, func() error { return os.RemoveAll(dir) }, nil
}
func executionDockerRun(prefix []string, args ...string) error {
	return sh.RunV("docker", append(append([]string{}, prefix...), args...)...)
}

// ExecutionPrepare fetches ONLY declared public upstream binaries/images and
// builds the trusted userspace tooling image. No repo source, credentials, or
// experiment scripts enter the networked builder context. ExecutionRootfs never
// calls this target implicitly: missing offline inputs are explicit failures.
func (Desktop) ExecutionPrepare() (retErr error) {
	lock, err := executionReadLock()
	if err != nil {
		return err
	}
	if err = os.MkdirAll(executionCache, 0700); err != nil {
		return err
	}
	prefix, cleanup, err := executionDocker()
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, cleanup()) }()
	client := &http.Client{Timeout: 15 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 10 || req.URL.Scheme != "https" {
			return errors.New("unsafe artifact redirect")
		}
		return nil
	}}
	for _, a := range lock.Artifacts {
		target := filepath.Join(executionCache, a.Name)
		if err = executionVerify(target, a.SHA256); err == nil {
			continue
		}
		if _, statErr := os.Lstat(target); !os.IsNotExist(statErr) {
			return fmt.Errorf("refuse overwriting existing input %s: %w", a.Name, err)
		}
		if a.URL == "" {
			continue
		} // Exported below, from a digest reference only.
		if !strings.HasPrefix(a.URL, "https://") {
			return fmt.Errorf("non-HTTPS artifact %s", a.Name)
		}
		response, err := client.Get(a.URL)
		if err != nil {
			return err
		}
		if response.StatusCode != http.StatusOK {
			return errors.Join(fmt.Errorf("fetch %s: %s", a.Name, response.Status), response.Body.Close())
		}
		f, err := os.OpenFile(target+".partial", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return errors.Join(err, response.Body.Close())
		}
		_, copyErr := io.Copy(f, io.LimitReader(response.Body, 4<<30))
		if err = errors.Join(copyErr, f.Close(), response.Body.Close()); err != nil {
			return err
		}
		if err = executionVerify(target+".partial", a.SHA256); err != nil {
			return err
		}
		if err = os.Rename(target+".partial", target); err != nil {
			return err
		}
	}
	for _, image := range lock.Images {
		target := filepath.Join(executionCache, image.Archive)
		if _, err = os.Lstat(target); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		if err = executionDockerRun(prefix, "pull", "--platform", "linux/arm64", image.Reference); err != nil {
			return fmt.Errorf("missing ARM64 image %s: %w", image.Reference, err)
		}
		if err = executionDockerRun(prefix, "save", "--output", target+".partial", image.Reference); err != nil {
			return err
		}
		var want string
		for _, a := range lock.Artifacts {
			if a.Name == image.Archive {
				want = a.SHA256
			}
		}
		if err = executionVerify(target+".partial", want); err != nil {
			return err
		}
		if err = os.Rename(target+".partial", target); err != nil {
			return err
		}
	}
	contextDir, err := os.MkdirTemp("", "oap-execution-builder-")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(contextDir)) }()
	dockerfile := filepath.Join(desktopDir, "execution-builder.Dockerfile")
	if err = desktopCopyFile(dockerfile, filepath.Join(contextDir, "Dockerfile")); err != nil {
		return err
	}
	if err = executionDockerRun(prefix, "build", "--platform", "linux/arm64", "--iidfile", filepath.Join(contextDir, "builder.id"), contextDir); err != nil {
		return err
	}
	id, err := os.ReadFile(filepath.Join(contextDir, "builder.id"))
	if err != nil {
		return err
	}
	recipeHash, err := executionHash(dockerfile)
	if err != nil {
		return err
	}
	record, err := json.Marshal(map[string]string{"imageID": strings.TrimSpace(string(id)), "dockerfileSHA256": recipeHash})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(executionCache, "builder.json"), record, 0600)
}

// ExecutionRootfs produces a cold ARM64 raw disk and digest manifest using only
// staged verified inputs. Go dependencies must already be present; GOPROXY=off.
func (Desktop) ExecutionRootfs() (retErr error) {
	lock, err := executionReadLock()
	if err != nil {
		return err
	}
	for _, a := range lock.Artifacts {
		if err = executionVerify(filepath.Join(executionCache, a.Name), a.SHA256); err != nil {
			return fmt.Errorf("missing or invalid offline input %s sha256:%s: %w; run mage desktop:executionPrepare separately", a.Name, a.SHA256, err)
		}
	}
	var builder struct {
		ImageID          string `json:"imageID"`
		DockerfileSHA256 string `json:"dockerfileSHA256"`
	}
	b, err := os.ReadFile(filepath.Join(executionCache, "builder.json"))
	if err != nil {
		return fmt.Errorf("missing declared userspace builder: %w", err)
	}
	if err = json.Unmarshal(b, &builder); err != nil {
		return err
	}
	if !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(builder.ImageID) {
		return errors.New("invalid prepared builder identity")
	}
	if err = executionVerify(filepath.Join(desktopDir, "execution-builder.Dockerfile"), builder.DockerfileSHA256); err != nil {
		return err
	}
	for source, dest := range map[string]string{executionLockPath: "lock.json", filepath.Join(desktopDir, "execution-rootfs-customize.sh"): "customize.sh", filepath.Join(desktopDir, "apvmguest.service"): "apvmguest.service", filepath.Join(desktopDir, "execution-startup-diagnostics.sh"): "execution-startup-diagnostics.sh"} {
		if err = desktopCopyFile(source, filepath.Join(executionCache, dest)); err != nil {
			return err
		}
	}
	if err = sh.RunWithV(map[string]string{"GOOS": "linux", "GOARCH": "arm64", "CGO_ENABLED": "0", "GOPROXY": "off", "GOTOOLCHAIN": "local"}, "go", "build", "-trimpath", "-ldflags=-buildid=", "-o", filepath.Join(executionCache, "apvmguest"), "./internal/cmd/apvmguest"); err != nil {
		return err
	}
	if err = sh.RunV("sh", filepath.Join(desktopDir, "execution-rootfs-customize.sh"), "--check-inputs", executionCache); err != nil {
		return err
	}
	if err = os.MkdirAll(desktopOutDir, 0700); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(desktopOutDir, ".execution-build-")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(temp)) }()
	inputAbs, err := filepath.Abs(executionCache)
	if err != nil {
		return err
	}
	outputAbs, err := filepath.Abs(temp)
	if err != nil {
		return err
	}
	prefix, cleanup, err := executionDocker()
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, cleanup()) }()
	if err = executionDockerRun(prefix, "run", "--rm", "--pull=never", "--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--memory=1g", "--cpus=2", "--mount", "type=bind,source="+inputAbs+",target=/inputs,readonly", "--mount", "type=bind,source="+outputAbs+",target=/output", builder.ImageID, "/inputs/customize.sh", "--build", "/inputs", "/output"); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		worker := filepath.Join(temp, "apvmworker")
		if err = sh.RunWithV(map[string]string{"CGO_ENABLED": "1", "GOPROXY": "off", "GOTOOLCHAIN": "local"}, "go", "build", "-trimpath", "-o", worker, "./internal/cmd/apvmworker"); err != nil {
			return err
		}
		if err = sh.RunV("codesign", "--force", "--options", "runtime", "--entitlements", filepath.Join(desktopDir, "vm.entitlements"), "-s", "-", worker); err != nil {
			return err
		}
		if err = sh.RunV("codesign", "--verify", "--strict", worker); err != nil {
			return err
		}
	}
	files := []string{"execution.raw"}
	manifestPath := filepath.Join(temp, "execution.manifest.json")
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		workerHash, err := executionHash(filepath.Join(temp, "apvmworker"))
		if err != nil {
			return err
		}
		b, err := os.ReadFile(manifestPath)
		if err != nil {
			return err
		}
		var manifest map[string]any
		if err = json.Unmarshal(b, &manifest); err != nil {
			return err
		}
		manifest["workerSHA256"] = workerHash
		b, err = json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			return err
		}
		if err = os.WriteFile(manifestPath, append(b, '\n'), 0600); err != nil {
			return err
		}
		files = append(files, "apvmworker")
	}
	if err = os.MkdirAll(executionOutput, 0700); err != nil {
		return err
	}
	// Publish the manifest after the complete disk and signed helper exist.
	files = append(files, "execution.manifest.json")
	for _, name := range files {
		if err = os.Rename(filepath.Join(temp, name), filepath.Join(executionOutput, name)); err != nil {
			return err
		}
	}
	fmt.Println("offline execution image and manifest:", executionOutput)
	return nil
}

// executionStageResources is opt-in packaging only; it never enables a runtime.
func executionStageResources(resources string) error {
	if os.Getenv("OAP_DESKTOP_EXECUTION_IMAGE") != "1" {
		return nil
	}
	source := executionOutput
	if prepared := os.Getenv("OAP_DESKTOP_EXECUTION_RESOURCES_DIR"); prepared != "" {
		if !filepath.IsAbs(prepared) {
			return errors.New("prepared execution resources directory must be absolute")
		}
		source = filepath.Clean(prepared)
	}
	var manifest struct {
		SHA256       string `json:"sha256"`
		WorkerSHA256 string `json:"workerSHA256"`
		PolicySHA256 string `json:"policySHA256"`
		Platform     string `json:"platform"`
		ColdBootOnly bool   `json:"coldBootOnly"`
	}
	b, err := os.ReadFile(filepath.Join(source, "execution.manifest.json"))
	if err != nil {
		return err
	}
	if err = json.Unmarshal(b, &manifest); err != nil {
		return err
	}
	if manifest.Platform != "linux/arm64" || !manifest.ColdBootOnly {
		return errors.New("invalid execution image manifest")
	}
	if err = executionVerify(filepath.Join(source, "execution.raw"), manifest.SHA256); err != nil {
		return err
	}
	if err = executionVerify(filepath.Join(source, "apvmworker"), manifest.WorkerSHA256); err != nil {
		return err
	}
	if manifest.PolicySHA256 != "" {
		if err = executionVerify(filepath.Join(source, "execution.policy.json"), manifest.PolicySHA256); err != nil {
			return err
		}
	}
	target := filepath.Join(resources, "execution")
	if err = os.MkdirAll(target, 0700); err != nil {
		return err
	}
	if _, err = desktopStageDiskImage(filepath.Join(source, "execution.raw"), filepath.Join(target, "execution.raw"), 0400, manifest.SHA256); err != nil {
		return err
	}
	for _, name := range []string{"execution.manifest.json", "apvmworker"} {
		if err = desktopCopyFile(filepath.Join(source, name), filepath.Join(target, name)); err != nil {
			return err
		}
	}
	if manifest.PolicySHA256 != "" {
		if err = desktopCopyFile(filepath.Join(source, "execution.policy.json"), filepath.Join(target, "execution.policy.json")); err != nil {
			return err
		}
	}
	return os.Chmod(filepath.Join(target, "apvmworker"), 0755)
}

// ExecutionWorker explicitly refreshes only the trusted signed host helper and
// its manifest. It does not rebuild or modify the accepted cold guest disk.
// Existing installations reject a changed manifest; accept it in a fresh isolated
// installation after review. App packaging never invokes this target implicitly.
func (Desktop) ExecutionWorker() (retErr error) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return errors.New("execution worker signing requires Apple Silicon macOS")
	}
	data, err := os.ReadFile(filepath.Join(executionOutput, "execution.manifest.json"))
	if err != nil {
		return err
	}
	catalog, err := host.ParsePreparedCatalog(data)
	if err != nil {
		return err
	}
	if err = executionVerify(filepath.Join(executionOutput, "execution.raw"), catalog.SHA256); err != nil {
		return err
	}
	if err = executionVerify(filepath.Join(executionOutput, "apvmworker"), catalog.WorkerSHA256); err != nil {
		return err
	}
	if err = sh.RunV("codesign", "--verify", "--strict", filepath.Join(executionOutput, "apvmworker")); err != nil {
		return err
	}
	var manifest map[string]any
	if err = json.Unmarshal(data, &manifest); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(desktopOutDir, ".execution-worker-")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(temp)) }()
	worker := filepath.Join(temp, "apvmworker")
	if err = sh.RunWithV(map[string]string{"CGO_ENABLED": "1", "GOPROXY": "off", "GOTOOLCHAIN": "local"}, "go", "build", "-trimpath", "-o", worker, "./internal/cmd/apvmworker"); err != nil {
		return err
	}
	if err = sh.RunV("codesign", "--force", "--options", "runtime", "--entitlements", filepath.Join(desktopDir, "vm.entitlements"), "-s", "-", worker); err != nil {
		return err
	}
	if err = sh.RunV("codesign", "--verify", "--strict", worker); err != nil {
		return err
	}
	hash, err := executionHash(worker)
	if err != nil {
		return err
	}
	manifest["workerSHA256"] = hash
	data, err = json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	nextManifest := filepath.Join(temp, "execution.manifest.json")
	if err = os.WriteFile(nextManifest, append(data, '\n'), 0600); err != nil {
		return err
	}
	if err = executionPublishWorker(worker, nextManifest, executionOutput, os.Rename); err != nil {
		return err
	}
	manifestHash, err := executionHash(filepath.Join(executionOutput, "execution.manifest.json"))
	if err != nil {
		return err
	}
	fmt.Println("prepared current-source signed worker:", hash, "manifest:", manifestHash, "disk unchanged:", catalog.SHA256)
	return nil
}

// Publish the manifest LAST. A failed intermediate publication leaves the old
// manifest paired with changed worker bytes, which packaging and startup reject.
func executionPublishWorker(worker, manifestPath, output string, rename func(string, string) error) error {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	var manifest struct {
		WorkerSHA256 string `json:"workerSHA256"`
	}
	if err = json.Unmarshal(data, &manifest); err != nil {
		return err
	}
	if err = executionVerify(worker, manifest.WorkerSHA256); err != nil {
		return err
	}
	for _, path := range []string{worker, manifestPath} {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		if err = errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	if err = rename(worker, filepath.Join(output, "apvmworker")); err != nil {
		return err
	}
	if err = rename(manifestPath, filepath.Join(output, "execution.manifest.json")); err != nil {
		return err
	}
	dir, err := os.Open(output)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
