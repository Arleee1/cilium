// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package kubernetes_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const spireBootstrapConfigMap = "cilium/templates/cilium-operator/spire-bootstrap-configmap.yaml"

func spireBootstrapEntries(t *testing.T, rendered map[string]string) map[string]*unstructured.Unstructured {
	t.Helper()
	cm := spireManifest[corev1.ConfigMap](t, rendered, spireBootstrapConfigMap)
	require.Len(t, cm.Data, 3)
	require.NotEmpty(t, cm.Data["clusterstaticentries.yaml"])
	entries := map[string]*unstructured.Unstructured{}
	for _, role := range []string{"agent", "ztunnel"} {
		entry := &unstructured.Unstructured{}
		require.NoError(t, yaml.UnmarshalStrict([]byte(cm.Data[role+".yaml"]), &entry.Object))
		require.Equal(t, "spire.spiffe.io/v1alpha1", entry.GetAPIVersion())
		require.Equal(t, "ClusterStaticEntry", entry.GetKind())
		require.Equal(t, "spire-bootstrap-"+role, entry.GetName())
		entries[entry.GetName()] = entry
	}
	return entries
}

func TestSpireHABootstrapWiring(t *testing.T) {
	rendered, err := renderZtunnelSpire(t, managedSpireCRD,
		"encryption.ztunnel.spire.trustDomain=workload.test,encryption.ztunnel.spire.install.namespace=identity-system,encryption.ztunnel.spire.install.agent.serviceAccount.name=agent-custom",
		"encryption.ztunnel.spire.install.server.controllerManager.entryIDPrefix=retained-prefix")
	require.NoError(t, err)
	alias := "spiffe://workload.test/ns/identity-system/sa/agent-custom"
	entries := spireBootstrapEntries(t, rendered)
	require.Len(t, entries, 2)
	expected := map[string]map[string]any{
		"spire-bootstrap-agent": {
			"spiffeID": alias, "parentID": "spiffe://workload.test/spire/server",
			"selectors": []any{"k8s_psat:cluster:default", "k8s_psat:agent_ns:identity-system", "k8s_psat:agent_sa:agent-custom"},
		},
		"spire-bootstrap-ztunnel": {
			"spiffeID": "spiffe://workload.test/ztunnel", "parentID": alias,
			"selectors": []any{"k8s:ns:kube-system", "k8s:sa:ztunnel-cilium"},
		},
	}
	for name, spec := range expected {
		require.Contains(t, entries, name)
		require.Equal(t, spec, entries[name].Object["spec"])
	}
	operator := spireManifest[appsv1.Deployment](t, rendered, "cilium/templates/cilium-operator/deployment.yaml")
	container := spireContainer(t, operator.Spec.Template.Spec, "cilium-operator")
	require.Contains(t, container.Args, ztunnelSpireFlag)
	cmBootstrap := spireManifest[corev1.ConfigMap](t, rendered, spireBootstrapConfigMap)
	require.Equal(t, operator.Namespace, cmBootstrap.Namespace)
	require.Equal(t, cmBootstrap.Name, spireVolume(t, operator.Spec.Template.Spec, "spire-bootstrap").ConfigMap.Name)
	require.Contains(t, container.VolumeMounts, corev1.VolumeMount{
		Name: "spire-bootstrap", MountPath: "/etc/cilium/spire-bootstrap", ReadOnly: true,
	})
	for path, manifest := range rendered {
		require.NotRegexp(t, `(?m)^kind: (ClusterStaticEntry|CustomResourceDefinition)$`, manifest, path)
		if path != "cilium/templates/cilium-operator/deployment.yaml" {
			require.NotContains(t, manifest, "mountPath: /etc/cilium/spire-bootstrap", path)
		}
	}
	cm := spireManifest[corev1.ConfigMap](t, rendered, spireServerPath+"controller-manager-configmap.yaml")
	var cfg map[string]any
	require.NoError(t, yaml.UnmarshalStrict([]byte(cm.Data["controller-manager.yaml"]), &cfg))
	require.Equal(t, true, cfg["watchClassless"])
	require.NotContains(t, cfg, "className")
	require.Equal(t, "retained-prefix", cfg["entryIDPrefix"])
	require.NotContains(t, cfg, "entryIDPrefixCleanup")
	require.Equal(t, map[string]any{
		"clusterStaticEntries": true, "clusterSPIFFEIDs": false, "clusterFederatedTrustDomains": false,
	}, cfg["reconcile"])

	rendered, err = renderZtunnelSpire(t, managedSpireCRD,
		"namespaceOverride=cilium-custom,serviceAccounts.ztunnel.name=ztunnel-custom")
	require.NoError(t, err)
	require.Equal(t, "cilium-custom", spireManifest[corev1.ConfigMap](t, rendered, spireBootstrapConfigMap).Namespace)
	entries = spireBootstrapEntries(t, rendered)
	require.Len(t, entries, 2)
	require.Contains(t, entries, "spire-bootstrap-agent")
	require.Contains(t, entries, "spire-bootstrap-ztunnel")
	require.Equal(t, []any{"k8s:ns:cilium-custom", "k8s:sa:ztunnel-custom"},
		entries["spire-bootstrap-ztunnel"].Object["spec"].(map[string]any)["selectors"])
}

func TestSpireHABootstrapRollout(t *testing.T) {
	checksum := func(overrides ...string) string {
		rendered, err := renderZtunnelSpire(t, append([]string{managedSpireCRD, "operator.rollOutPods=false"}, overrides...)...)
		require.NoError(t, err)
		operator := spireManifest[appsv1.Deployment](t, rendered, "cilium/templates/cilium-operator/deployment.yaml")
		sum := operator.Spec.Template.Annotations["checksum/spire-bootstrap"]
		require.NotEmpty(t, sum)
		return sum
	}
	before := checksum()
	require.NotEqual(t, before, checksum("cluster.name=other"))
	require.NotEqual(t, before, checksum("serviceAccounts.ztunnel.name=other"))
}

func TestSpireUpgradeRegistrationScope(t *testing.T) {
	for _, tt := range []struct {
		name, previousPrefix, prefix string
		wantError                    bool
	}{
		{"default prefix unchanged", "cilium", "cilium", false},
		{"custom prefix unchanged", "retained", "retained", false},
		{"prefix change", "retained", "cilium", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lookup := func(apiVersion, kind, namespace, name string) (map[string]any, error) {
				if apiVersion != "v1" || kind != "ConfigMap" {
					return map[string]any{}, nil
				}
				require.Equal(t, "cilium-spire", namespace)
				require.Equal(t, "spire-controller-manager", name)
				return map[string]any{"data": map[string]any{
					"controller-manager.yaml": fmt.Sprintf("watchClassless: true\nentryIDPrefix: %q\n", tt.previousPrefix),
				}}, nil
			}
			_, err := renderSpireChart(t, spireRenderOptions{upgrade: true, lookup: lookup},
				managedSpireCRD, "encryption.ztunnel.spire.install.server.controllerManager.entryIDPrefix="+tt.prefix)
			if tt.wantError {
				require.ErrorContains(t, err, "requires a planned registration migration")
			} else {
				require.NoError(t, err)
			}
		})
	}
	for _, config := range []string{"", "not: [valid", "watchClassless: true"} {
		_, err := renderSpireChart(t, spireRenderOptions{
			upgrade: true,
			lookup: func(apiVersion, kind, namespace, name string) (map[string]any, error) {
				if kind == "ConfigMap" {
					return map[string]any{"data": map[string]any{"controller-manager.yaml": config}}, nil
				}
				return map[string]any{}, nil
			},
		}, managedSpireCRD)
		require.ErrorContains(t, err, "Cannot read existing chart-managed SCM configuration")
	}
	_, err := renderSpireChart(t, spireRenderOptions{
		upgrade: true,
		lookup: func(apiVersion, kind, namespace, name string) (map[string]any, error) {
			if kind == "ConfigMap" {
				return nil, errors.New("cannot read existing SCM ConfigMap")
			}
			return map[string]any{}, nil
		},
	}, managedSpireCRD)
	require.ErrorContains(t, err, "cannot read existing SCM ConfigMap")
}

func TestSpireHAStructuredValidation(t *testing.T) {
	for _, tt := range []struct {
		name, values, want string
	}{
		{"empty prefix", "encryption.ztunnel.spire.install.server.controllerManager.entryIDPrefix=", "entryIDPrefix"},
		{"blank prefix", "encryption.ztunnel.spire.install.server.controllerManager.entryIDPrefix= ", "entryIDPrefix"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, skipSchema := range []bool{false, true} {
				_, err := renderSpireChart(t, spireRenderOptions{skipSchema: skipSchema}, managedSpireCRD, tt.values)
				require.ErrorContains(t, err, tt.want)
			}
		})
	}
}

func TestSpireHAReplicasValidation(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, value := range []any{nil, "2", false, 0, -1, 1.5, 2147483648, []any{2}, map[string]any{}} {
			for _, skipSchema := range []bool{false, true} {
				t.Run(fmt.Sprintf("enabled=%t/value=%v/schema=%t", enabled, value, !skipSchema), func(t *testing.T) {
					values := map[string]any{"encryption": map[string]any{"ztunnel": map[string]any{"spire": map[string]any{
						"ha": map[string]any{"enabled": enabled, "replicas": value},
					}}}}
					_, err := renderSpireChart(t, spireRenderOptions{values: values, skipSchema: skipSchema},
						ztunnelSpireValues, "encryption.ztunnel.spire.install.enabled=true")
					require.Error(t, err)
					require.Contains(t, err.Error(), "replicas")
				})
			}
		}
	}
	for _, count := range []int{1, 2, 3, 2147483647} {
		for _, skipSchema := range []bool{false, true} {
			_, err := renderSpireChart(t, spireRenderOptions{skipSchema: skipSchema},
				"encryption.ztunnel.spire.ha.enabled=false", fmt.Sprintf("encryption.ztunnel.spire.ha.replicas=%d", count))
			require.Error(t, err, "explicit counts must fail even with SPIRE itself disabled")
			rendered, err := renderSpireChart(t, spireRenderOptions{skipSchema: skipSchema}, managedSpireCRD,
				fmt.Sprintf("encryption.ztunnel.spire.ha.replicas=%d", count))
			require.NoError(t, err)
			sts := spireManifest[appsv1.StatefulSet](t, rendered, spireServerPath+"statefulset.yaml")
			require.EqualValues(t, count, *sts.Spec.Replicas)
		}
	}
}
