// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package kubernetes_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

func TestSpireDatastoreTransition(t *testing.T) {
	const root = "encryption.ztunnel.spire.install.server.ca.upstreamSecret=existing-root"
	const legacy = ztunnelSpireValues + ",encryption.ztunnel.spire.install.enabled=true"
	const path = spireServerPath + "statefulset.yaml"
	before, err := renderZtunnelSpire(t, legacy)
	require.NoError(t, err)
	for _, tt := range []struct {
		name string
		want string
	}{
		{"transition", "reset"}, {"single HA", "reset"}, {"install", ""}, {"offline", ""},
		{"non-HA upgrade", ""}, {"persistent to disposable", ""}, {"previously disposable", ""},
		{"already HA", ""}, {"HA rollout complete", ""}, {"HA rollout incomplete", "has not finished"}, {"foreign release", "release ownership"},
		{"unidentified mode", "previous SPIRE server mode"}, {"foreign pod", "legacy SPIRE writer"},
		{"no writer", "legacy SPIRE writer"}, {"shared claim", "Another pod"},
		{"unexpected database", "server configuration"}, {"lookup denied", "not permitted"},
		{"self-signed single server", "also removes CA records"},
		{"RWOP claim", "ReadWriteOnce"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			objects := map[string]map[string]any{}
			sts := map[string]any{}
			require.NoError(t, yaml.Unmarshal([]byte(before[path]), &sts))
			spec := sts["spec"].(map[string]any)
			meta := func(id string) map[string]any {
				return map[string]any{"uid": id, "generation": 1, "labels": map[string]any{"app.kubernetes.io/managed-by": "Helm"},
					"annotations": map[string]any{"meta.helm.sh/release-name": "cilium", "meta.helm.sh/release-namespace": "kube-system"}}
			}
			sts["metadata"] = meta("sts-id")
			sts["status"] = map[string]any{"observedGeneration": 1, "currentRevision": "old", "updateRevision": "old"}
			objects["StatefulSet/spire-server"] = sts
			cm := map[string]any{}
			require.NoError(t, yaml.Unmarshal([]byte(before[spireServerPath+"configmap.yaml"]), &cm))
			cm["metadata"] = meta("cm-id")
			objects["ConfigMap/spire-server"] = cm
			pvc := map[string]any{"metadata": meta("pvc-id"), "status": map[string]any{"phase": "Bound"}, "spec": map[string]any{"accessModes": []any{"ReadWriteOnce"}}}
			objects["PersistentVolumeClaim/spire-data-spire-server-0"] = pvc
			template := spec["template"].(map[string]any)["spec"].(map[string]any)
			podSpec := map[string]any{"nodeName": "node-a", "containers": template["containers"],
				"volumes": append(template["volumes"].([]any), map[string]any{"name": "spire-data", "persistentVolumeClaim": map[string]any{"claimName": "spire-data-spire-server-0"}})}
			owner := map[string]any{"name": "spire-server", "uid": "sts-id", "controller": true, "kind": "StatefulSet"}
			pod := map[string]any{"metadata": map[string]any{"name": "spire-server-0", "uid": "pod-id", "ownerReferences": []any{owner}, "labels": map[string]any{"controller-revision-hash": "old"}},
				"spec": podSpec, "status": map[string]any{"phase": "Running"}}
			objects["Pod/"] = map[string]any{"items": []any{pod}}

			opts := spireRenderOptions{upgrade: true, lookup: func(api, kind, ns, name string) (map[string]any, error) {
				if ns != "cilium-spire" {
					return nil, nil
				}
				if kind == "PersistentVolumeClaim" && tt.name == "lookup denied" {
					return nil, errors.New("not permitted")
				}
				return objects[kind+"/"+name], nil
			}}
			values := []string{managedSpireCRD, root}
			switch tt.name {
			case "transition":
				values = append(values, "encryption.ztunnel.spire.install.server.initContainers[0].name=custom,encryption.ztunnel.spire.install.server.initContainers[0].image=example")
			case "single HA":
				values = append(values, "encryption.ztunnel.spire.ha.replicas=1")
			case "install":
				opts.upgrade = false
			case "offline":
				opts.lookup = nil
			case "non-HA upgrade":
				values = []string{legacy}
			case "persistent to disposable":
				values = append(values, disposableSpire)
			case "previously disposable":
				delete(spec, "volumeClaimTemplates")
			case "already HA", "HA rollout complete", "HA rollout incomplete":
				template["containers"].([]any)[0].(map[string]any)["name"] = "spire-controller-manager"
				if tt.name != "already HA" {
					template["initContainers"] = []any{map[string]any{"name": "spire-datastore-reset"}}
					sts["status"].(map[string]any)["readyReplicas"] = spec["replicas"]
				}
				if tt.name == "HA rollout incomplete" {
					sts["status"].(map[string]any)["updateRevision"] = "new"
				}
			case "foreign release":
				sts["metadata"].(map[string]any)["annotations"].(map[string]any)["meta.helm.sh/release-namespace"] = "other"
			case "unidentified mode":
				template["containers"] = []any{map[string]any{"name": "spire-server"}}
			case "foreign pod":
				owner["uid"] = "other"
			case "no writer":
				delete(objects, "Pod/")
			case "shared claim":
				objects["Pod/"]["items"] = []any{pod, map[string]any{"metadata": map[string]any{"name": "other"}, "spec": podSpec}}
			case "unexpected database":
				cm["data"] = map[string]any{"server.conf": "other datastore"}
			case "self-signed single server":
				values = []string{managedSpireCRD, "encryption.ztunnel.spire.ha.replicas=1"}
			case "RWOP claim":
				pvc["spec"].(map[string]any)["accessModes"] = []any{"ReadWriteOncePod"}
			}
			rendered, err := renderSpireChart(t, opts, values...)
			if tt.want != "reset" && tt.want != "" {
				require.ErrorContains(t, err, tt.want)
				return
			}
			require.NoError(t, err)
			if tt.want == "" {
				require.NotContains(t, rendered[path], "spire-datastore-reset")
				return
			}
			docs := strings.Split(rendered[path], "\n---\n")
			require.Len(t, docs, 3)
			var updated appsv1.StatefulSet
			require.NoError(t, yaml.UnmarshalStrict([]byte(docs[0]), &updated))
			reset := updated.Spec.Template.Spec.InitContainers[0]
			if tt.name == "transition" {
				require.Equal(t, "custom", updated.Spec.Template.Spec.InitContainers[1].Name)
			}
			require.Equal(t, "reset", reset.Command[6])
			require.Equal(t, "metadata.name", reset.Env[0].ValueFrom.FieldRef.FieldPath)
			require.Equal(t, []corev1.VolumeMount{{Name: "spire-data", MountPath: "/run/spire/data"}}, reset.VolumeMounts)
			for i, event := range []string{"pre-upgrade", "pre-rollback"} {
				var hook corev1.Pod
				require.NoError(t, yaml.UnmarshalStrict([]byte(docs[i+1]), &hook))
				require.Equal(t, event, hook.Annotations["helm.sh/hook"])
				require.Equal(t, []string{"arm", "rollback"}[i], hook.Spec.Containers[0].Command[6])
				require.Equal(t, reset.Command[5], hook.Spec.Containers[0].Command[5])
				require.False(t, *hook.Spec.AutomountServiceAccountToken)
				require.Len(t, hook.Spec.Volumes, 1)
				require.Equal(t, "spire-data-spire-server-0", hook.Spec.Volumes[0].PersistentVolumeClaim.ClaimName)
			}
		})
	}
}

func TestSpireDatastoreResetOnDisk(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	write := func(name, data string) { require.NoError(t, os.WriteFile(path(name), []byte(data), 0600)) }
	db := "datastore.sqlite3"
	write(db, "SQLite format 3\x00legacy /ztunnel")
	for _, file := range []string{db + "-wal", db + "-shm", db + "-journal", db + ".backup", "keys.json", "other"} {
		write(file, "keep unless SQLite")
	}
	run := func(mode, pod string) error {
		cmd := exec.CommandContext(t.Context(), "sh", "cilium/files/spire/reset-datastore.sh", dir, "transition", mode)
		cmd.Env = append(os.Environ(), "POD_NAME="+pod)
		output, err := cmd.CombinedOutput()
		t.Logf("%s: %s", mode, output)
		return err
	}
	const zero = "spire-server-0"
	require.Error(t, run("reset", zero), "a missing pre-upgrade hook cannot authorize an erase")
	require.NoError(t, run("arm", "hook"))
	require.NoError(t, run("arm", "hook"))
	require.Error(t, run("rollback", "hook"), "do not replay a pending erase")
	require.NoError(t, run("reset", "spire-server-1"))
	require.FileExists(t, path(db+"-wal"))
	require.NoError(t, os.Rename(path(db), path("original")))
	write(db, "different datastore")
	require.Error(t, run("reset", zero))
	require.NoError(t, os.Rename(path("original"), path(db)))
	require.NoError(t, os.Remove(path(db+"-shm")))
	require.NoError(t, os.Symlink(path("keys.json"), path(db+"-shm")))
	require.Error(t, run("reset", zero))
	require.FileExists(t, path(db))
	require.NoError(t, os.Remove(path(db+"-shm")))
	require.NoError(t, run("reset", zero))
	for _, file := range []string{db, db + "-wal", db + "-shm", db + "-journal"} {
		require.NoFileExists(t, path(file))
	}
	for _, file := range []string{"keys.json", "other", db + ".backup"} {
		data, err := os.ReadFile(path(file))
		require.NoError(t, err)
		require.Equal(t, "keep unless SQLite", string(data))
	}
	write(db, "new SCM database")
	write(db+"-wal", "new WAL")
	require.NoError(t, run("reset", zero))
	require.NoError(t, run("rollback", "hook"))
	require.NoError(t, run("arm", "hook"))
	for file, want := range map[string]string{db: "new SCM database", db + "-wal": "new WAL"} {
		data, err := os.ReadFile(path(file))
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
}
