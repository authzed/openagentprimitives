//go:build mage

package main

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The missing-image regression must fail before any external command can pull.
func TestExecutionInputsIdentifyMissingDigest(t *testing.T) {
	script, err := filepath.Abs("../build/desktop/execution-rootfs-customize.sh")
	require.NoError(t, err)
	_, err = os.Stat(script)
	require.NoError(t, err, "separate execution recipe must exist")
	dir := t.TempDir()
	lock := `{"schema":1,"artifacts":[{"name":"node.tar","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lock.json"), []byte(lock), 0600))
	output, err := exec.Command("sh", script, "--check-inputs", dir).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "missing offline input node.tar sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
}

func TestExecutionLockPinsARM64Inputs(t *testing.T) {
	b, err := os.ReadFile("../pkg/platform/desktopvm/execution-images.lock.json")
	require.NoError(t, err)
	var lock struct {
		Schema    int                                                  `json:"schema"`
		Platform  string                                               `json:"platform"`
		Artifacts []struct{ Name, Version, URL, SHA256 string }        `json:"artifacts"`
		Images    []struct{ Role, Reference, ImageID, Archive string } `json:"images"`
	}
	require.NoError(t, json.Unmarshal(b, &lock))
	require.Equal(t, 1, lock.Schema)
	require.Equal(t, "linux/arm64", lock.Platform)
	required := map[string]bool{"base.qcow2": false, "docker.tgz": false, "kind": false, "kubectl": false, "node.tar": false, "workload.tar": false}
	for _, a := range lock.Artifacts {
		require.Regexp(t, "^[a-f0-9]{64}$", a.SHA256)
		require.NotEmpty(t, a.Version)
		if _, ok := required[a.Name]; ok {
			required[a.Name] = true
		}
	}
	for name, present := range required {
		require.True(t, present, name)
	}
	require.Len(t, lock.Images, 2)
	for _, im := range lock.Images {
		require.Contains(t, im.Reference, "@sha256:")
		require.True(t, strings.HasPrefix(im.ImageID, "sha256:"))
		require.NotEmpty(t, im.Archive)
	}
}

// Corrupt content must never be packaged under a formerly valid digest.
func TestExecutionPackagingRejectsChangedDisk(t *testing.T) {
	old, err := os.Getwd()
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.Chdir(dir))
	defer func() { require.NoError(t, os.Chdir(old)) }()
	t.Setenv("OAP_DESKTOP_EXECUTION_IMAGE", "1")
	require.NoError(t, os.MkdirAll(executionOutput, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "execution.raw"), []byte("tampered"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "execution.manifest.json"), []byte(`{"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","platform":"linux/arm64","coldBootOnly":true}`), 0600))
	err = executionStageResources(filepath.Join(dir, "Resources"))
	require.ErrorContains(t, err, "digest mismatch")
	_, err = os.Stat(filepath.Join(dir, "Resources", "execution", "execution.raw"))
	require.True(t, os.IsNotExist(err))
}

func TestExecutionPackagingStagesVerifiedPreparedPolicy(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "prepared")
	require.NoError(t, os.Mkdir(source, 0o700))
	disk, worker, policy := []byte("disk"), []byte("worker"), []byte(`{"schema":1}`)
	for name, data := range map[string][]byte{"execution.raw": disk, "apvmworker": worker, "execution.policy.json": policy} {
		require.NoError(t, os.WriteFile(filepath.Join(source, name), data, 0o600))
	}
	hash := func(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
	manifest := fmt.Sprintf(`{"sha256":%q,"workerSHA256":%q,"policySHA256":%q,"platform":"linux/arm64","coldBootOnly":true}`,
		hash(disk), hash(worker), hash(policy))
	require.NoError(t, os.WriteFile(filepath.Join(source, "execution.manifest.json"), []byte(manifest), 0o600))
	t.Setenv("OAP_DESKTOP_EXECUTION_IMAGE", "1")
	t.Setenv("OAP_DESKTOP_EXECUTION_RESOURCES_DIR", source)
	target := filepath.Join(dir, "Resources")
	require.NoError(t, executionStageResources(target))
	staged, err := os.ReadFile(filepath.Join(target, "execution", "execution.policy.json"))
	require.NoError(t, err)
	require.Equal(t, policy, staged)
	require.NoError(t, os.WriteFile(filepath.Join(source, "execution.policy.json"), []byte("changed"), 0o600))
	require.ErrorContains(t, executionStageResources(filepath.Join(dir, "Rejected")), "digest mismatch")
}

func TestExecutionInputsRejectCorruptionAndSymlinks(t *testing.T) {
	script, err := filepath.Abs("../build/desktop/execution-rootfs-customize.sh")
	require.NoError(t, err)
	for _, symlink := range []bool{false, true} {
		t.Run(map[bool]string{false: "digest mismatch", true: "symlink"}[symlink], func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "lock.json"), []byte(`{"schema":1,"artifacts":[{"name":"node.tar","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}`), 0600))
			if symlink {
				require.NoError(t, os.Symlink("lock.json", filepath.Join(dir, "node.tar")))
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "node.tar"), []byte("wrong image"), 0600))
			}
			output, err := exec.Command("sh", script, "--check-inputs", dir).CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(output), "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		})
	}
}

// Exercise the filesystem inspector against real ext4 metadata, not source text
// or booleans copied into a manifest. Removing sanitation makes these fail.
func TestExecutionFilesystemRejectsPersistedState(t *testing.T) {
	builder := os.Getenv("OAP_EXECUTION_TEST_BUILDER")
	if builder == "" {
		t.Skip("requires explicitly prepared offline userspace builder")
	}
	script, err := filepath.Abs("../build/desktop/execution-rootfs-customize.sh")
	require.NoError(t, err)
	prefix, cleanup, err := executionDocker()
	require.NoError(t, err)
	defer func() { require.NoError(t, cleanup()) }()
	cases := []struct{ name, path, content, want string }{
		{"pristine", "", "", "verified pristine filesystem"},
		{"authorization", "home/ubuntu/.ssh/authorized_keys", "synthetic public key", "non-pristine image directory /home"},
		{"private key", "etc/ssh/ssh_host_ed25519_key", "synthetic private key fixture", "non-pristine image directory /etc/ssh"},
		{"machine identity", "etc/machine-id", "persisted-id", "persisted machine identity"},
		{"random seed", "var/lib/systemd/random-seed", "persisted entropy fixture", "non-pristine image directory /var/lib/systemd"},
		{"network config", "etc/netplan/50-cloud-init.yaml", "network: {}", "non-pristine image directory /etc/netplan"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tree := filepath.Join(dir, "tree")
			require.NoError(t, os.MkdirAll(filepath.Join(tree, "etc"), 0700))
			require.NoError(t, os.Mkdir(filepath.Join(tree, "work"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(tree, "etc/machine-id"), nil, 0600))
			if tc.path != "" {
				target := filepath.Join(tree, tc.path)
				require.NoError(t, os.MkdirAll(filepath.Dir(target), 0700))
				require.NoError(t, os.WriteFile(target, []byte(tc.content), 0600))
			}
			args := append(append([]string{}, prefix...), "run", "--rm", "--pull=never", "--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--mount", "type=bind,source="+filepath.Dir(script)+",target=/inputs,readonly", "--mount", "type=bind,source="+dir+",target=/fixture", builder, "-c", "mkfs.ext4 -q -d /fixture/tree /fixture/root.ext4 8192 && sh /inputs/execution-rootfs-customize.sh --verify-root /fixture/root.ext4")
			output, err := exec.Command("docker", args...).CombinedOutput()
			if tc.path == "" {
				require.NoError(t, err, string(output))
			} else {
				require.Error(t, err, string(output))
			}
			require.Contains(t, string(output), tc.want)
		})
	}
}

func TestExecutionPackagingRejectsChangedWorker(t *testing.T) {
	old, err := os.Getwd()
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.Chdir(dir))
	defer func() { require.NoError(t, os.Chdir(old)) }()
	t.Setenv("OAP_DESKTOP_EXECUTION_IMAGE", "1")
	require.NoError(t, os.MkdirAll(executionOutput, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "execution.raw"), nil, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "apvmworker"), []byte("replaced worker"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "execution.manifest.json"), []byte(`{"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","workerSHA256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","platform":"linux/arm64","coldBootOnly":true}`), 0600))
	require.ErrorContains(t, executionStageResources(filepath.Join(dir, "Resources")), "digest mismatch")
}

func TestExecutionInputsRejectMissingARM64Image(t *testing.T) {
	script, err := filepath.Abs("../build/desktop/execution-rootfs-customize.sh")
	require.NoError(t, err)
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "node.tar")
	f, err := os.Create(archivePath)
	require.NoError(t, err)
	writer := tar.NewWriter(f)
	config := []byte(`{"architecture":"amd64","os":"linux"}`)
	for _, entry := range []struct {
		name string
		data []byte
	}{{"manifest.json", []byte(`[{"Config":"config.json","Layers":[]}]`)}, {"config.json", config}} {
		require.NoError(t, writer.WriteHeader(&tar.Header{Name: entry.name, Mode: 0600, Size: int64(len(entry.data))}))
		_, err = writer.Write(entry.data)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	require.NoError(t, f.Close())
	archiveBytes, err := os.ReadFile(archivePath)
	require.NoError(t, err)
	lock := fmt.Sprintf(`{"artifacts":[{"name":"node.tar","sha256":"%x"}],"images":[{"archive":"node.tar","imageID":"sha256:%x","reference":"synthetic/node@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}`, sha256.Sum256(archiveBytes), sha256.Sum256(config))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lock.json"), []byte(lock), 0600))
	output, err := exec.Command("sh", script, "--check-inputs", dir).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "missing ARM64 offline image synthetic/node@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
}

func TestExecutionPackagingCopiesOnlyVerifiedExecutionArtifacts(t *testing.T) {
	old, err := os.Getwd()
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.Chdir(dir))
	defer func() { require.NoError(t, os.Chdir(old)) }()
	t.Setenv("OAP_DESKTOP_EXECUTION_IMAGE", "1")
	require.NoError(t, os.MkdirAll(executionOutput, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "execution.raw"), nil, 0600))
	worker := []byte("synthetic signed-worker placeholder")
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "apvmworker"), worker, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "unrelated-key"), []byte("synthetic fixture"), 0600))
	manifest := fmt.Sprintf(`{"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","workerSHA256":"%x","platform":"linux/arm64","coldBootOnly":true}`, sha256.Sum256(worker))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "execution.manifest.json"), []byte(manifest), 0600))
	resources := filepath.Join(dir, "Resources")
	require.NoError(t, executionStageResources(resources))
	target := filepath.Join(resources, "execution")
	previousDisk, err := os.Stat(filepath.Join(target, "execution.raw"))
	require.NoError(t, err)
	require.NoError(t, executionStageResources(resources), "repeat packaging must replace the read-only disk")
	nextDisk, err := os.Stat(filepath.Join(target, "execution.raw"))
	require.NoError(t, err)
	require.False(t, os.SameFile(previousDisk, nextDisk), "packaging must publish a new independent inode")
	packagedManifest, err := os.ReadFile(filepath.Join(target, "execution.manifest.json"))
	require.NoError(t, err)
	require.Equal(t, []byte(manifest), packagedManifest)
	entries, err := os.ReadDir(target)
	require.NoError(t, err)
	require.Len(t, entries, 3)
	got, err := os.ReadFile(filepath.Join(target, "apvmworker"))
	require.NoError(t, err)
	require.Equal(t, worker, got)
	info, err := os.Stat(filepath.Join(target, "apvmworker"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0755), info.Mode().Perm())
	info, err = os.Stat(filepath.Join(target, "execution.raw"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0400), info.Mode().Perm())
}

func TestExecutionWorkerPublicationFailureLeavesBundleRejected(t *testing.T) {
	old, err := os.Getwd()
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.Chdir(dir))
	defer func() { require.NoError(t, os.Chdir(old)) }()
	t.Setenv("OAP_DESKTOP_EXECUTION_IMAGE", "1")
	require.NoError(t, os.MkdirAll(executionOutput, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "execution.raw"), nil, 0400))
	previous := []byte("previous verified worker")
	next := []byte("new verified worker")
	manifest := func(worker []byte) []byte {
		return []byte(fmt.Sprintf(`{"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","workerSHA256":"%x","platform":"linux/arm64","coldBootOnly":true}`, sha256.Sum256(worker)))
	}
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "apvmworker"), previous, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(executionOutput, "execution.manifest.json"), manifest(previous), 0600))
	temp := t.TempDir()
	worker := filepath.Join(temp, "apvmworker")
	file := filepath.Join(temp, "execution.manifest.json")
	require.NoError(t, os.WriteFile(worker, next, 0755))
	require.NoError(t, os.WriteFile(file, manifest(next), 0600))
	err = executionPublishWorker(worker, file, executionOutput, func(src, dst string) error {
		if filepath.Base(dst) == "execution.manifest.json" {
			return errors.New("injected publish failure")
		}
		return os.Rename(src, dst)
	})
	require.Error(t, err)
	require.ErrorContains(t, executionStageResources(filepath.Join(dir, "Resources")), "digest mismatch")
	current, err := os.ReadFile(filepath.Join(executionOutput, "execution.manifest.json"))
	require.NoError(t, err)
	require.Equal(t, manifest(previous), current)
}

func TestExecutionFilesystemRequiresRealWorkDirectory(t *testing.T) {
	builder := os.Getenv("OAP_EXECUTION_TEST_BUILDER")
	if builder == "" {
		t.Skip("requires explicitly prepared offline userspace builder")
	}
	script, err := filepath.Abs("../build/desktop/execution-rootfs-customize.sh")
	require.NoError(t, err)
	prefix, cleanup, err := executionDocker()
	require.NoError(t, err)
	defer func() { require.NoError(t, cleanup()) }()
	for _, kind := range []string{"directory", "missing", "symlink", "file"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			tree := filepath.Join(dir, "tree")
			require.NoError(t, os.MkdirAll(filepath.Join(tree, "etc"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(tree, "etc/machine-id"), nil, 0600))
			switch kind {
			case "directory":
				require.NoError(t, os.Mkdir(filepath.Join(tree, "work"), 0700))
			case "symlink":
				require.NoError(t, os.Symlink("etc", filepath.Join(tree, "work")))
			case "file":
				require.NoError(t, os.WriteFile(filepath.Join(tree, "work"), nil, 0600))
			}
			args := append(append([]string{}, prefix...), "run", "--rm", "--pull=never", "--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--mount", "type=bind,source="+filepath.Dir(script)+",target=/inputs,readonly", "--mount", "type=bind,source="+dir+",target=/fixture", builder, "-c", "mkfs.ext4 -q -d /fixture/tree /fixture/root.ext4 8192 && sh /inputs/execution-rootfs-customize.sh --verify-root /fixture/root.ext4")
			output, err := exec.Command("docker", args...).CombinedOutput()
			if kind == "directory" {
				require.NoError(t, err, string(output))
			} else {
				require.Error(t, err, string(output))
				require.Contains(t, string(output), "canonical /work must be a real directory")
			}
		})
	}
}

func TestExecutionFilesystemRequiresCanonicalGuestService(t *testing.T) {
	builder := os.Getenv("OAP_EXECUTION_TEST_BUILDER")
	if builder == "" {
		t.Skip("requires explicitly prepared offline userspace builder")
	}
	script, err := filepath.Abs("../build/desktop/execution-rootfs-customize.sh")
	require.NoError(t, err)
	prefix, cleanup, err := executionDocker()
	require.NoError(t, err)
	defer func() { require.NoError(t, cleanup()) }()
	for _, root := range []string{"/work", "/workspace", "/work-other"} {
		t.Run(strings.TrimPrefix(root, "/"), func(t *testing.T) {
			dir := t.TempDir()
			unitDir := filepath.Join(dir, "tree/etc/systemd/system")
			require.NoError(t, os.MkdirAll(unitDir, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(unitDir, "apvmguest@.service"), []byte("[Service]\nExecStart=/usr/local/bin/apvmguest --root="+root+" --stdio\n"), 0600))
			args := append(append([]string{}, prefix...), "run", "--rm", "--pull=never", "--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--mount", "type=bind,source="+filepath.Dir(script)+",target=/inputs,readonly", "--mount", "type=bind,source="+dir+",target=/fixture", builder, "-c", "mkfs.ext4 -q -d /fixture/tree /fixture/root.ext4 8192 && sh /inputs/execution-rootfs-customize.sh --verify-service /fixture/root.ext4")
			output, err := exec.Command("docker", args...).CombinedOutput()
			if root == "/work" {
				require.NoError(t, err, string(output))
			} else {
				require.Error(t, err, string(output))
				require.Contains(t, string(output), "guest service must use canonical /work root")
			}
		})
	}
}
