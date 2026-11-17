// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package kubernetes_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const (
	ztunnelSpireValues = "encryption.enabled=true,encryption.type=ztunnel,encryption.ztunnel.ca.type=spire,encryption.ztunnel.spire.install.enabled=false"
	ztunnelSpireHA     = "encryption.ztunnel.spire.ha.enabled=true"
	ztunnelSpireFlag   = "--mesh-auth-spire-ha-bootstrap-entries"
)

func renderZtunnelSpire(t *testing.T, overrides ...string) (map[string]string, error) {
	t.Helper()
	return renderSpireChart(t, spireRenderOptions{}, overrides...)
}

func TestZtunnelSpireCRDRendering(t *testing.T) {
	tests := []struct {
		name       string
		values     []string
		wantCRD    bool
		noOperator bool
		noRole     bool
		wantSPIRE  bool
		extraArgs  []string
	}{
		{name: "defaults"},
		{
			name:   "internal CA",
			values: []string{"encryption.enabled=true,encryption.type=ztunnel"},
		},
		{
			name:   "Entry API external SPIRE default",
			values: []string{ztunnelSpireValues},
		},
		{
			name:   "Entry API external SPIRE explicit",
			values: []string{ztunnelSpireValues, "encryption.ztunnel.spire.ha.enabled=false"},
		},
		{
			name:      "Entry API chart-managed SPIRE",
			values:    []string{ztunnelSpireValues, "encryption.ztunnel.spire.install.enabled=true"},
			wantSPIRE: true,
		},
		{
			name:      "CRD chart-managed SPIRE",
			values:    []string{ztunnelSpireValues, ztunnelSpireHA, "encryption.ztunnel.spire.install.enabled=true"},
			wantCRD:   true,
			wantSPIRE: true,
		},
		{
			name:      "externally managed RBAC",
			values:    []string{managedSpireCRD, "rbac.create=false"},
			wantCRD:   true,
			noRole:    true,
			wantSPIRE: true,
		},
		{
			name:      "externally managed operator ServiceAccount",
			values:    []string{managedSpireCRD, "serviceAccounts.operator.create=false"},
			wantCRD:   true,
			noRole:    true,
			wantSPIRE: true,
		},
		{
			name:      "unrelated Entry API arguments",
			values:    []string{ztunnelSpireValues},
			extraArgs: []string{"--log-level=debug", "--leader-election-lease-duration=30s"},
		},
		{
			name:      "unrelated CRD arguments",
			values:    []string{managedSpireCRD},
			wantCRD:   true,
			wantSPIRE: true,
			extraArgs: []string{"--log-level=debug", "--leader-election-lease-duration=30s"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := slices.Clone(tt.values)
			for i, arg := range tt.extraArgs {
				values = append(values, fmt.Sprintf("operator.extraArgs[%d]=%s", i, arg))
			}
			rendered, err := renderZtunnelSpire(t, values...)
			require.NoError(t, err)

			deploymentYAML := strings.TrimSpace(rendered["cilium/templates/cilium-operator/deployment.yaml"])
			if tt.noOperator {
				require.Empty(t, deploymentYAML)
			} else {
				var deployment appsv1.Deployment
				require.NoError(t, yaml.Unmarshal([]byte(deploymentYAML), &deployment))
				require.Equal(t, "cilium-operator", deployment.Name)
				require.Len(t, deployment.Spec.Template.Spec.Containers, 1)
				args := []string{"--config-dir=/tmp/cilium/config-map", "--debug=$(CILIUM_DEBUG)"}
				if tt.wantCRD {
					actual := deployment.Spec.Template.Spec.Containers[0].Args
					require.Len(t, spireBootstrapEntries(t, rendered), 2)
					require.True(t, strings.HasPrefix(actual[2], ztunnelSpireFlag+"="))
					args = append(args, actual[2])
				}
				require.Equal(t, append(args, tt.extraArgs...), deployment.Spec.Template.Spec.Containers[0].Args)
			}

			roleYAML := strings.TrimSpace(rendered["cilium/templates/cilium-operator/clusterrole.yaml"])
			if tt.noRole {
				require.Empty(t, roleYAML)
			} else {
				var role rbacv1.ClusterRole
				require.NoError(t, yaml.Unmarshal([]byte(roleYAML), &role))
				require.Equal(t, "cilium-operator", role.Name)
				var rules []rbacv1.PolicyRule
				for _, rule := range role.Rules {
					if slices.Contains(rule.APIGroups, "spire.spiffe.io") || slices.Contains(rule.Resources, "clusterstaticentries") {
						rules = append(rules, rule)
					}
				}
				if tt.wantCRD {
					require.Equal(t, []rbacv1.PolicyRule{{
						APIGroups: []string{"spire.spiffe.io"},
						Resources: []string{"clusterstaticentries"},
						Verbs:     []string{"get", "list", "create", "update", "delete"},
					}}, rules)
				} else {
					require.Empty(t, rules)
				}
			}

			hasSPIRE := false
			for name, manifest := range rendered {
				if strings.HasPrefix(name, "cilium/templates/spire/") && strings.TrimSpace(manifest) != "" {
					hasSPIRE = true
				}
			}
			require.Equal(t, tt.wantSPIRE, hasSPIRE)
		})
	}
}

func TestZtunnelSpireCRDValidation(t *testing.T) {
	for _, override := range []string{
		"encryption.enabled=false",
		"encryption.type=ipsec",
		"encryption.type=wireguard",
		"encryption.ztunnel.ca.type=internal",
		"operator.enabled=false",
	} {
		t.Run(override, func(t *testing.T) {
			_, err := renderZtunnelSpire(t, ztunnelSpireValues, ztunnelSpireHA, override)
			require.ErrorContains(t, err, "encryption.ztunnel.spire.ha.enabled=true requires operator.enabled=true, encryption.enabled=true, encryption.type=ztunnel and encryption.ztunnel.ca.type=spire")
		})
	}
	t.Run("external SPIRE", func(t *testing.T) {
		_, err := renderZtunnelSpire(t, ztunnelSpireValues, ztunnelSpireHA, "encryption.ztunnel.spire.install.enabled=false")
		require.ErrorContains(t, err, "encryption.ztunnel.spire.ha.enabled=true requires encryption.ztunnel.spire.install.enabled=true")
	})
	for _, value := range []string{"enabled", "1"} {
		t.Run("non-boolean "+value, func(t *testing.T) {
			_, err := renderZtunnelSpire(t, ztunnelSpireValues, "encryption.ztunnel.spire.ha.enabled="+value)
			require.ErrorContains(t, err, "enabled")
			require.ErrorContains(t, err, "boolean")
		})
	}
}

func TestZtunnelSpireCRDExtraArgs(t *testing.T) {
	for _, ha := range []bool{false, true} {
		for _, arg := range []string{ztunnelSpireFlag, ztunnelSpireFlag + "=", ztunnelSpireFlag + "=[]", ztunnelSpireFlag + "=true"} {
			t.Run(fmt.Sprintf("ha=%t/%s", ha, arg), func(t *testing.T) {
				_, err := renderZtunnelSpire(t,
					ztunnelSpireValues,
					fmt.Sprintf("encryption.ztunnel.spire.ha.enabled=%t", ha),
					"operator.extraArgs[0]=--log-level=debug",
					"operator.extraArgs[1]="+arg,
				)
				require.ErrorContains(t, err, "Remove "+ztunnelSpireFlag+" from operator.extraArgs and use encryption.ztunnel.spire.ha.enabled instead")
			})
		}
	}
	t.Run("raw flag without SPIRE configuration", func(t *testing.T) {
		_, err := renderZtunnelSpire(t, "operator.extraArgs[0]="+ztunnelSpireFlag)
		require.ErrorContains(t, err, "Remove "+ztunnelSpireFlag+" from operator.extraArgs and use encryption.ztunnel.spire.ha.enabled instead")
	})
}
