//go:build mage

package main

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAcceptanceInputsRequirePinnedArtifactAndOCIIdentities(t *testing.T) {
	data, err := os.ReadFile("../build/desktop/acceptance-inputs.lock.json")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "lock.json")
	require.NoError(t, os.WriteFile(path, data, 0600))
	_, err = acceptanceReadInputs(path)
	require.NoError(t, err)
	for _, section := range []string{"artifacts", "images"} {
		t.Run(section, func(t *testing.T) {
			var value map[string]any
			require.NoError(t, json.Unmarshal(data, &value))
			first := value[section].([]any)[0].(map[string]any)
			if section == "artifacts" {
				first["sha256"] = ""
			} else {
				first["reference"] = first["tag"]
			}
			changed, err := json.Marshal(value)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, changed, 0600))
			_, err = acceptanceReadInputs(path)
			require.Error(t, err)
		})
	}
}

func TestAcceptanceArchiveRetagsWithoutChangingLayers(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source.tar")
	dst := filepath.Join(dir, "bundle.tar")
	f, err := os.Create(src)
	require.NoError(t, err)
	w := tar.NewWriter(f)
	for _, entry := range []struct{ name, data string }{{"layer.tar", "synthetic layer bytes"}, {"index.json", `{"manifests":[{"annotations":{"io.containerd.image.name":"task-owned/operator:dev"}}]}`}, {"oci-layout", `{"imageLayoutVersion":"1.0.0"}`}, {"manifest.json", `[{"Config":"config.json","RepoTags":["task-owned/operator:dev"],"Layers":["layer.tar"]}]`}} {
		require.NoError(t, w.WriteHeader(&tar.Header{Name: entry.name, Mode: 0600, Size: int64(len(entry.data))}))
		_, err = w.Write([]byte(entry.data))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	require.NoError(t, acceptanceRetagArchive(src, dst, map[string]string{"task-owned/operator:dev": "spicebox-operator:dev"}))
	f, err = os.Open(dst)
	require.NoError(t, err)
	defer f.Close()
	r := tar.NewReader(f)
	_, err = r.Next()
	require.NoError(t, err)
	layer, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, "synthetic layer bytes", string(layer))
	_, err = r.Next()
	require.NoError(t, err)
	manifest, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Contains(t, string(manifest), "spicebox-operator:dev")
	require.NotContains(t, string(manifest), "task-owned")
	require.Error(t, acceptanceRetagArchive(src, filepath.Join(dir, "bad.tar"), map[string]string{}))
}

func TestAcceptanceControlRootfsRefusesUnverifiedInputs(t *testing.T) {
	script, err := filepath.Abs("../build/desktop/acceptance-cluster-customize.sh")
	require.NoError(t, err)
	output, err := exec.Command("sh", script, "--check-inputs", t.TempDir()).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "missing trusted control input manifest")
}

func TestAcceptanceRequiredDatabasesArePinnedAndExported(t *testing.T) {
	lock, err := acceptanceReadInputs("../build/desktop/acceptance-inputs.lock.json")
	require.NoError(t, err)
	for _, tag := range []string{"neo4j:5.26-community", "pgvector/pgvector:pg17"} {
		t.Run(tag, func(t *testing.T) {
			manifest := map[string]string{"neo4j:5.26-community": "neo4j/statefulset.yaml", "pgvector/pgvector:pg17": "postgres/deployment.yaml"}[tag]
			installed, err := os.ReadFile("../pkg/platform/manifests/" + manifest)
			require.NoError(t, err)
			require.Contains(t, string(installed), "image: "+tag+"\n", "archive alias must match the actual installed manifest")
			require.True(t, acceptanceDependencyImage(tag), "required database must enter saved archive")
			found := false
			for _, im := range lock.Images {
				if im.Tag == tag {
					found = true
					require.Contains(t, im.Reference, tag+"@sha256:")
					require.Len(t, im.ImageID, 71)
				}
			}
			require.True(t, found, "required database must be declared and verified before export")
		})
	}
	require.False(t, acceptanceDependencyImage("gcr.io/distroless/static:nonroot"))
	require.False(t, acceptanceDependencyImage("debian:bookworm-slim"))
}

func TestAcceptanceDatabaseArchivePreservesInstalledTags(t *testing.T) {
	lock, err := acceptanceReadInputs("../build/desktop/acceptance-inputs.lock.json")
	require.NoError(t, err)
	var entries []map[string]any
	tags := map[string]string{}
	for _, im := range lock.Images {
		if acceptanceDependencyImage(im.Tag) {
			alias := "private/" + fmt.Sprint(len(entries)) + ":dev"
			tags[alias] = im.Tag
			entries = append(entries, map[string]any{"Config": "config.json", "RepoTags": []string{alias}, "Layers": []string{"layer.tar"}})
		}
	}
	d := t.TempDir()
	src := filepath.Join(d, "src.tar")
	dst := filepath.Join(d, "dst.tar")
	f, err := os.Create(src)
	require.NoError(t, err)
	w := tar.NewWriter(f)
	b, err := json.Marshal(entries)
	require.NoError(t, err)
	require.NoError(t, w.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0600, Size: int64(len(b))}))
	_, err = w.Write(b)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	require.NoError(t, acceptanceRetagArchive(src, dst, tags))
	f, err = os.Open(dst)
	require.NoError(t, err)
	defer f.Close()
	r := tar.NewReader(f)
	_, err = r.Next()
	require.NoError(t, err)
	b, err = io.ReadAll(r)
	require.NoError(t, err)
	var got []struct{ RepoTags []string }
	require.NoError(t, json.Unmarshal(b, &got))
	var installed []string
	for _, m := range got {
		installed = append(installed, m.RepoTags...)
	}
	require.Contains(t, installed, "neo4j:5.26-community")
	require.Contains(t, installed, "pgvector/pgvector:pg17")
}

func TestAcceptanceRequiredDatabasePinsFailClosed(t *testing.T) {
	data, err := os.ReadFile("../build/desktop/acceptance-inputs.lock.json")
	require.NoError(t, err)
	for _, tag := range []string{"neo4j:5.26-community", "pgvector/pgvector:pg17"} {
		for _, bad := range []string{"missing", "mutable", "no config identity"} {
			t.Run(tag+"/"+bad, func(t *testing.T) {
				var lock acceptanceInputs
				require.NoError(t, json.Unmarshal(data, &lock))
				found := false
				for i, im := range lock.Images {
					if im.Tag != tag {
						continue
					}
					found = true
					switch bad {
					case "missing":
						lock.Images = append(lock.Images[:i], lock.Images[i+1:]...)
					case "mutable":
						lock.Images[i].Reference = tag
					case "no config identity":
						lock.Images[i].ImageID = ""
					}
					break
				}
				require.True(t, found)
				b, err := json.Marshal(lock)
				require.NoError(t, err)
				p := filepath.Join(t.TempDir(), "lock.json")
				require.NoError(t, os.WriteFile(p, b, 0600))
				_, err = acceptanceReadInputs(p)
				require.Error(t, err)
			})
		}
	}
}
