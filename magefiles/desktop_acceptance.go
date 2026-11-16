//go:build mage

package main

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/apimage"
	"github.com/magefile/mage/sh"
)

const acceptanceCache = desktopCacheDir + "/acceptance"
const acceptanceOutput = desktopOutDir + "/acceptance-cluster"
const acceptanceLockPath = desktopDir + "/acceptance-inputs.lock.json"

type acceptanceInputs struct {
	Schema    int                                        `json:"schema"`
	Platform  string                                     `json:"platform"`
	Artifacts []executionArtifact                        `json:"artifacts"`
	Images    []struct{ Tag, Reference, ImageID string } `json:"images"`
}

func acceptanceReadInputs(path string) (acceptanceInputs, error) {
	var v acceptanceInputs
	data, err := os.ReadFile(path)
	if err != nil {
		return v, err
	}
	if err = json.Unmarshal(data, &v); err != nil {
		return v, err
	}
	digest := regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	if v.Schema != 1 || v.Platform != "linux/arm64" || len(v.Artifacts) != 2 || len(v.Images) != 7 {
		return v, errors.New("invalid acceptance input policy")
	}
	for _, a := range v.Artifacts {
		if a.Name == "" || filepath.Base(a.Name) != a.Name || !strings.HasPrefix(a.URL, "https://") || !digest.MatchString("sha256:"+a.SHA256) {
			return v, errors.New("unpinned acceptance artifact")
		}
	}
	for _, im := range v.Images {
		parts := strings.Split(im.Reference, "@")
		if len(parts) != 2 || parts[0] != im.Tag || !digest.MatchString(parts[1]) || !digest.MatchString(im.ImageID) {
			return v, errors.New("unpinned acceptance OCI image")
		}
	}
	return v, nil
}

// acceptanceRetagArchive changes only Docker's manifest tag metadata. Daemon
// tags are task-unique; the user's :dev tags and running services are untouched.
func acceptanceRetagArchive(src, dst string, tags map[string]string) (result error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, in.Close()) }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, out.Close()) }()
	reader, writer := tar.NewReader(in), tar.NewWriter(out)
	defer func() { result = errors.Join(result, writer.Close()) }()
	found := false
	for {
		h, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		// Modern Docker archives carry both formats. Keep only the Docker
		// manifest so containerd cannot prefer stale OCI index annotations.
		if h.Name == "index.json" || h.Name == "oci-layout" {
			continue
		}
		if h.Name == "manifest.json" {
			if found || h.Size > 1<<20 {
				return errors.New("invalid Docker archive manifest")
			}
			found = true
			data, err := io.ReadAll(reader)
			if err != nil {
				return err
			}
			var entries []map[string]json.RawMessage
			if err = json.Unmarshal(data, &entries); err != nil {
				return err
			}
			seen := map[string]bool{}
			for _, entry := range entries {
				var names []string
				if err = json.Unmarshal(entry["RepoTags"], &names); err != nil {
					return err
				}
				if len(names) == 0 {
					return errors.New("untagged acceptance image")
				}
				for i, name := range names {
					target, ok := tags[name]
					if !ok || seen[name] {
						return fmt.Errorf("unexpected acceptance image %q", name)
					}
					seen[name] = true
					names[i] = target
				}
				entry["RepoTags"], err = json.Marshal(names)
				if err != nil {
					return err
				}
			}
			if len(seen) != len(tags) {
				return errors.New("missing acceptance archive image")
			}
			data, err = json.Marshal(entries)
			if err != nil {
				return err
			}
			h.Size = int64(len(data))
			if err = writer.WriteHeader(h); err != nil {
				return err
			}
			if _, err = writer.Write(data); err != nil {
				return err
			}
		} else {
			if err = writer.WriteHeader(h); err != nil {
				return err
			}
			if _, err = io.Copy(writer, reader); err != nil {
				return err
			}
		}
	}
	if !found {
		return errors.New("missing Docker archive manifest")
	}
	return nil
}

func acceptanceDownload(a executionArtifact) (result error) {
	target := filepath.Join(acceptanceCache, a.Name)
	if err := executionVerify(target, a.SHA256); err == nil {
		return nil
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		return fmt.Errorf("existing acceptance input is invalid: %s", a.Name)
	}
	c := &http.Client{Timeout: 15 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 10 || req.URL.Scheme != "https" {
			return errors.New("unsafe artifact redirect")
		}
		return nil
	}}
	response, err := c.Get(a.URL)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, response.Body.Close()) }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch %s: %s", a.Name, response.Status)
	}
	f, err := os.CreateTemp(acceptanceCache, ".download-")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, os.Remove(f.Name())) }()
	_, copyErr := io.Copy(f, io.LimitReader(response.Body, 4<<30))
	if err = errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	if err = executionVerify(f.Name(), a.SHA256); err != nil {
		return err
	}
	return desktopCopyFile(f.Name(), target)
}

// AcceptancePrepare fetches declared public control-plane dependencies only.
// It never runs experiment input and never imports the user's Docker credentials.
func (Desktop) AcceptancePrepare() (result error) {
	lock, err := acceptanceReadInputs(acceptanceLockPath)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(acceptanceCache, 0700); err != nil {
		return err
	}
	for _, a := range lock.Artifacts {
		if err = acceptanceDownload(a); err != nil {
			return err
		}
	}
	prefix, cleanup, err := executionDocker()
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, cleanup()) }()
	for _, im := range lock.Images {
		if err = executionDockerRun(prefix, "pull", "--platform", "linux/arm64", im.Reference); err != nil {
			return err
		}
		output, err := exec.Command("docker", append(append([]string{}, prefix...), "image", "inspect", "--format", "{{.Id}}", im.Reference)...).Output()
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(output)) != im.ImageID {
			return fmt.Errorf("acceptance image config identity mismatch: %s", im.Tag)
		}
	}
	return nil
}

// AcceptanceImages builds current-source services offline, with source-only
// binary contexts. No SSH keys, reports, repository metadata or disks enter Docker.
// The reduced sandbox supports only this fixture's session pod liveness; native
// ToolCalls must all dispatch through desktop-vm, never through this pod.
func (Desktop) AcceptanceImages() (result error) {
	lock, err := acceptanceReadInputs(acceptanceLockPath)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(acceptanceOutput, 0700); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(desktopOutDir, ".acceptance-oci-")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, os.RemoveAll(temp)) }()
	prefix, cleanup, err := executionDocker()
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, cleanup()) }()
	bases := map[string]string{}
	for _, im := range lock.Images {
		output, err := exec.Command("docker", append(append([]string{}, prefix...), "image", "inspect", "--format", "{{.Id}}", im.Reference)...).Output()
		if err != nil {
			return fmt.Errorf("missing prepared %s: %w", im.Tag, err)
		}
		if strings.TrimSpace(string(output)) != im.ImageID {
			return fmt.Errorf("changed prepared %s", im.Tag)
		}
		bases[im.Tag] = im.Reference
	}
	env := map[string]string{"GOOS": "linux", "GOARCH": "arm64", "CGO_ENABLED": "0", "GOPROXY": "off", "GOTOOLCHAIN": "local"}
	bins := filepath.Join(temp, "bin")
	if err = os.Mkdir(bins, 0700); err != nil {
		return err
	}
	packages := []string{"./internal/cmd/apguest", "./internal/cmd/apvmrelay"}
	for _, im := range apimage.AlwaysOnImages() {
		if im.Target != "sandbox" {
			packages = append(packages, "./internal/cmd/"+im.Target)
		}
	}
	args := append([]string{"build", "-trimpath", "-o", bins + string(filepath.Separator)}, packages...)
	if err = sh.RunWithV(env, "go", args...); err != nil {
		return err
	}
	for _, name := range []string{"apguest", "apvmrelay"} {
		if err = desktopCopyFile(filepath.Join(bins, name), filepath.Join(acceptanceOutput, name)); err != nil {
			return err
		}
	}
	taskTag := "oap-acceptance-" + strings.TrimPrefix(filepath.Base(temp), ".acceptance-oci-")
	tags := map[string]string{}
	var aliases []string
	for _, im := range apimage.AlwaysOnImages() {
		ctx := filepath.Join(temp, im.Target)
		if err = os.Mkdir(ctx, 0700); err != nil {
			return err
		}
		var recipe string
		if im.Target == "sandbox" {
			recipe = "FROM " + bases["debian:bookworm-slim"] + "\nUSER 1000:1000\nWORKDIR /work\nCMD [\"sleep\",\"infinity\"]\n"
		} else {
			dest := "/usr/local/bin/" + im.Target
			if im.Target == "operator" {
				dest = "/spicebox-operator"
			}
			if im.Target == "runner" {
				dest = "/usr/local/bin/agentprimitives-runner"
			}
			recipe = "FROM " + bases["gcr.io/distroless/static:nonroot"] + "\nCOPY binary " + dest + "\nUSER 65532:65532\nENTRYPOINT [\"" + dest + "\"]\n"
			if err = desktopCopyFile(filepath.Join(bins, im.Target), filepath.Join(ctx, "binary")); err != nil {
				return err
			}
			if err = os.Chmod(filepath.Join(ctx, "binary"), 0755); err != nil {
				return err
			}
			if im.Target == "webd" {
				for _, source := range []string{"THIRD_PARTY_NOTICES.md", "third_party/licenses/Inter-OFL.txt", "third_party/licenses/JetBrains-Mono-OFL.txt"} {
					if err = desktopCopyFile(source, filepath.Join(ctx, filepath.Base(source))); err != nil {
						return err
					}
					recipe += "COPY " + filepath.Base(source) + " /licenses/" + filepath.Base(source) + "\n"
				}
			}
		}
		if err = os.WriteFile(filepath.Join(ctx, "Dockerfile"), []byte(recipe), 0600); err != nil {
			return err
		}
		alias := taskTag + "/" + im.Target + ":dev"
		if err = executionDockerRun(prefix, "build", "--platform", "linux/arm64", "--network=none", "--pull=false", "-t", alias, ctx); err != nil {
			return err
		}
		tags[alias] = im.LocalRef()
		aliases = append(aliases, alias)
	}
	for i, im := range lock.Images {
		if !acceptanceDependencyImage(im.Tag) {
			continue
		}
		alias := fmt.Sprintf("%s/dependency-%d:dev", taskTag, i)
		if err = executionDockerRun(prefix, "tag", im.Reference, alias); err != nil {
			return err
		}
		tags[alias] = im.Tag
		aliases = append(aliases, alias)
	}
	source := filepath.Join(temp, "images.tar")
	if err = executionDockerRun(prefix, append([]string{"save", "-o", source}, aliases...)...); err != nil {
		return err
	}
	staged := filepath.Join(temp, "images-minimal.tar")
	if err = acceptanceRetagArchive(source, staged, tags); err != nil {
		return err
	}
	if err = desktopCopyFile(staged, filepath.Join(acceptanceOutput, "images-minimal.tar")); err != nil {
		return err
	}
	// Remove only our unique aliases; upstream pinned images and all user tags remain.
	if err = executionDockerRun(prefix, append([]string{"image", "rm"}, aliases...)...); err != nil {
		return err
	}
	return nil
}

// AcceptanceRootfs builds only the private trusted control-cluster image. Its
// fresh SSH private key is never mounted into the userspace builder.
func (Desktop) AcceptanceRootfs() (result error) {
	lock, err := acceptanceReadInputs(acceptanceLockPath)
	if err != nil {
		return err
	}
	for _, a := range lock.Artifacts {
		if err = executionVerify(filepath.Join(acceptanceCache, a.Name), a.SHA256); err != nil {
			return err
		}
	}
	execution, err := executionReadLock()
	if err != nil {
		return err
	}
	if err = executionVerify(filepath.Join(executionCache, "base.qcow2"), execution.Artifacts[0].SHA256); err != nil {
		return err
	}
	var builder struct{ ImageID, DockerfileSHA256 string }
	data, err := os.ReadFile(filepath.Join(executionCache, "builder.json"))
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, &builder); err != nil {
		return err
	}
	if err = executionVerify(filepath.Join(desktopDir, "execution-builder.Dockerfile"), builder.DockerfileSHA256); err != nil {
		return err
	}
	if !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(builder.ImageID) {
		return errors.New("invalid control builder identity")
	}
	temp, err := os.MkdirTemp(desktopOutDir, ".acceptance-rootfs-")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, os.RemoveAll(temp)) }()
	inputs, output, keys := filepath.Join(temp, "inputs"), filepath.Join(temp, "output"), filepath.Join(temp, "keys")
	for _, dir := range []string{inputs, output, keys} {
		if err = os.Mkdir(dir, 0700); err != nil {
			return err
		}
	}
	pub, err := desktopGenerateSSHKeypair(filepath.Join(keys, desktopSSHKeyName))
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(inputs, "authorized_keys"), []byte(pub+"\n"), 0600); err != nil {
		return err
	}
	sources := map[string]string{"base.qcow2": filepath.Join(executionCache, "base.qcow2"), "k3s": filepath.Join(acceptanceCache, "k3s"), "k3s-airgap-images-arm64.tar.zst": filepath.Join(acceptanceCache, "k3s-airgap-images-arm64.tar.zst")}
	for _, name := range []string{"apguest", "apvmrelay", "images-minimal.tar"} {
		sources[name] = filepath.Join(acceptanceOutput, name)
	}
	for _, name := range []string{"acceptance-diagnostics.sh", "acceptance-diagnostics.service", "k3s.service", "apguest.service", "apvmrelay.service", "ssh-hostkeys.service", "ssh-service-hostkeys.conf", "10-ap-dhcp.network", "wait-online-timeout.conf", "k3s-config.yaml", "sshd-ap.conf"} {
		sources[name] = filepath.Join(desktopDir, name)
	}
	pins := map[string]string{}
	for name, source := range sources {
		if err = desktopCopyFile(source, filepath.Join(inputs, name)); err != nil {
			return err
		}
		hash, err := executionHash(filepath.Join(inputs, name))
		if err != nil {
			return err
		}
		pins[name] = hash
	}
	pins["authorized_keys"], err = executionHash(filepath.Join(inputs, "authorized_keys"))
	if err != nil {
		return err
	}
	data, err = json.Marshal(pins)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(inputs, "inputs.json"), data, 0600); err != nil {
		return err
	}
	if err = desktopCopyFile(filepath.Join(desktopDir, "acceptance-cluster-customize.sh"), filepath.Join(inputs, "customize.sh")); err != nil {
		return err
	}
	if err = sh.RunV("sh", filepath.Join(inputs, "customize.sh"), "--check-inputs", inputs); err != nil {
		return err
	}
	inputAbs, err := filepath.Abs(inputs)
	if err != nil {
		return err
	}
	outputAbs, err := filepath.Abs(output)
	if err != nil {
		return err
	}
	prefix, cleanup, err := executionDocker()
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, cleanup()) }()
	if err = executionDockerRun(prefix, "run", "--rm", "--pull=never", "--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--memory=1g", "--cpus=2", "--mount", "type=bind,source="+inputAbs+",target=/inputs,readonly", "--mount", "type=bind,source="+outputAbs+",target=/output", builder.ImageID, "/inputs/customize.sh", "--build", "/inputs", "/output"); err != nil {
		return err
	}
	for _, name := range []string{"rootfs.img", "cluster.manifest.json"} {
		if err = desktopCopyFile(filepath.Join(output, name), filepath.Join(acceptanceOutput, name)); err != nil {
			return err
		}
	}
	if err = desktopCopyFile(filepath.Join(keys, desktopSSHKeyName), filepath.Join(acceptanceOutput, desktopSSHKeyName)); err != nil {
		return err
	}
	return os.Chmod(filepath.Join(acceptanceOutput, desktopSSHKeyName), 0600)
}

// acceptanceDependencyImage selects prepared services for the control archive,
// excluding bases used only while building first-party images.
func acceptanceDependencyImage(tag string) bool {
	return strings.HasPrefix(tag, "ghcr.io/authzed/") || strings.HasPrefix(tag, "nats:") ||
		tag == "neo4j:5.26-community" || tag == "pgvector/pgvector:pg17"
}
