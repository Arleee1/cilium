// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package spire

import (
	"strings"
	"testing"

	"github.com/cilium/hive"
	"github.com/cilium/hive/cell"
	"github.com/cilium/hive/hivetest"
	"github.com/spf13/pflag"
	"github.com/spiffe/spire-api-sdk/proto/spire/api/types"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"

	ztunnel "github.com/cilium/cilium/operator/pkg/ztunnel/config"
	"github.com/cilium/cilium/pkg/k8s/client"
	k8sClient "github.com/cilium/cilium/pkg/k8s/client/testutils"
)

func TestClientBackendWiring(t *testing.T) {
	for _, tt := range []struct {
		name    string
		caType  ztunnel.CAType
		ztunnel bool
		crd     bool
		wantErr bool
	}{
		{name: "disabled", caType: ztunnel.CATypeInternal},
		{name: "disabled SPIRE", caType: ztunnel.CATypeSpire},
		{name: "internal ztunnel", caType: ztunnel.CATypeInternal, ztunnel: true},
		{name: "direct SPIRE ztunnel", caType: ztunnel.CATypeSpire, ztunnel: true},
		{name: "CRD SPIRE ztunnel", caType: ztunnel.CATypeSpire, ztunnel: true, crd: true},
		{name: "CRD requires ztunnel", caType: ztunnel.CATypeSpire, crd: true, wantErr: true},
		{name: "CRD requires SPIRE CA", caType: ztunnel.CATypeInternal, ztunnel: true, crd: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log := hivetest.Logger(t)
			_, cs := k8sClient.NewFakeClientset(log)
			var registration SpireClient
			h := hive.New(
				Cell,
				cell.Config(ztunnel.DefaultConfig),
				cell.Provide(func() client.Clientset { return cs }),
				cell.Invoke(func(c SpireClient) {
					registration = c
				}),
			)
			h.Viper().Set("ztunnel-ca-type", string(tt.caType))
			h.Viper().Set("enable-ztunnel", tt.ztunnel)
			if tt.crd {
				flags := pflag.NewFlagSet("spire", pflag.ContinueOnError)
				h.RegisterFlags(flags)
				require.NoError(t, flags.Parse([]string{"--" + HABootstrapEntriesFlag + "=" + testBootstrapConfig(t, "test.cilium").BootstrapEntries}))
			}
			h.Viper().Set("mesh-auth-spiffe-trust-domain", "test.cilium")
			err := h.Populate(log)
			if tt.wantErr {
				require.ErrorContains(t, err, "requires enable-ztunnel and ztunnel-ca-type=spire")
				return
			}
			require.NoError(t, err)
			if !tt.ztunnel || tt.caType != ztunnel.CATypeSpire {
				require.Nil(t, registration)
				return
			}
			_, prunes := registration.(ServiceAccountPruner)
			require.Equal(t, tt.crd, prunes)
			require.NotNil(t, registration.Initialized())
			select {
			case <-registration.Initialized():
				t.Fatal("backend initialized before lifecycle startup")
			default:
			}
			var entryCfg SpireEntryConfig
			if tt.crd {
				crd, ok := registration.(*CRDClient)
				require.True(t, ok)
				require.Equal(t, "test.cilium", crd.trustDomain)
				entryCfg = crd.entryCfg
				crd.client = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()).Resource(clusterStaticEntryGVR)
				_, err := crd.crds.Create(t.Context(), establishedCRD(t), metav1.CreateOptions{})
				require.NoError(t, err)
				require.NoError(t, h.Start(log, t.Context()))
				select {
				case <-registration.Initialized():
				default:
					t.Fatal("CRD backend did not initialize")
				}
				require.NoError(t, h.Stop(log, t.Context()))
			} else {
				direct, ok := registration.(*EntryClient)
				require.True(t, ok)
				require.Same(t, cs, direct.k8sClient)
				require.Nil(t, direct.entry)
				wantCfg := defaultClientConfig
				wantCfg.SpiffeTrustDomain = "test.cilium"
				require.Equal(t, wantCfg, direct.cfg)
				entryCfg = direct.entryCfg
			}
			want := DefaultSpireEntryConfig()
			if tt.crd {
				want.ParentID = "/ns/cilium-spire/sa/spire-agent"
			}
			require.Equal(t, want.entry("test.cilium", "shop/checkout"), entryCfg.entry("test.cilium", "shop/checkout"))
		})
	}
}

func TestSpireEntryConfig(t *testing.T) {
	cfg := DefaultSpireEntryConfig()
	require.Equal(t, &types.Entry{
		SpiffeId: &types.SPIFFEID{TrustDomain: "test.cilium", Path: "/ns/shop/sa/checkout"},
		ParentId: &types.SPIFFEID{TrustDomain: "test.cilium", Path: "/ztunnel"},
		Selectors: []*types.Selector{
			{Type: "k8s", Value: "ns:shop"},
			{Type: "k8s", Value: "sa:checkout"},
		},
	}, cfg.entry("test.cilium", "shop/checkout"))
}

type clientsetWithRestConfig struct {
	client.Clientset
	config *rest.Config
}

func (c clientsetWithRestConfig) RestConfig() *rest.Config {
	return c.config
}

func TestCRDClientConstructionErrors(t *testing.T) {
	log := hivetest.Logger(t)
	fake, cs := k8sClient.NewFakeClientset(log)
	cfg := testBootstrapConfig(t, "spiffe.cilium")
	p := params{
		Logger: log, Lifecycle: &cell.DefaultLifecycle{},
		ClientConfig: cfg, EntryConfig: DefaultSpireEntryConfig(),
		ZtunnelConfig: ztunnel.Config{EnableZTunnel: true, CAType: ztunnel.CATypeSpire},
	}
	registration, err := NewClient(p)
	require.ErrorContains(t, err, "requires a Kubernetes client")
	require.True(t, registration == nil, "constructor errors must return a nil interface")
	fake.Disable()
	p.K8sClient = cs
	_, err = NewClient(p)
	require.ErrorContains(t, err, "requires a Kubernetes client")
	_, cs = k8sClient.NewFakeClientset(log)
	p.K8sClient = clientsetWithRestConfig{Clientset: cs}
	_, err = NewClient(p)
	require.ErrorContains(t, err, "requires a Kubernetes client")
	p.K8sClient = clientsetWithRestConfig{Clientset: cs, config: &rest.Config{Host: "https://[invalid"}}
	_, err = NewClient(p)
	require.ErrorContains(t, err, "create Kubernetes client")
	p.ClientConfig.SpiffeTrustDomain = "invalid/domain"
	_, err = NewClient(p)
	require.ErrorContains(t, err, "invalid SPIRE CRD trust domain")
}

func TestCRDClientAliasParentEntries(t *testing.T) {
	log := hivetest.Logger(t)
	_, cs := k8sClient.NewFakeClientset(log)
	var registration SpireClient
	h := hive.New(
		Cell,
		cell.Config(ztunnel.DefaultConfig),
		cell.Provide(func() client.Clientset { return cs }),
		cell.Invoke(func(c SpireClient) { registration = c }),
	)
	bootstrap := strings.NewReplacer(
		"/ns/cilium-spire/sa/spire-agent", "/ns/identity-system/sa/agent-custom",
		"agent_ns:cilium-spire", "agent_ns:identity-system",
		"agent_sa:spire-agent", "agent_sa:agent-custom",
	).Replace(testBootstrapConfig(t, "spiffe.cilium").BootstrapEntries)
	h.Viper().Set("enable-ztunnel", true)
	h.Viper().Set("ztunnel-ca-type", "spire")
	h.Viper().Set(HABootstrapEntriesFlag, bootstrap)
	h.Viper().Set("mesh-auth-spiffe-trust-domain", "spiffe.cilium")
	require.NoError(t, h.Populate(log))
	crd := registration.(*CRDClient)
	for _, namespace := range []string{"shop", "payments"} {
		for _, account := range []string{"default", "app", "unused"} {
			obj, err := crd.buildClusterStaticEntry(namespace + "/" + account)
			require.NoError(t, err)
			require.Equal(t, "ztunnel-"+namespace+"."+account, obj.GetName())
			require.Equal(t, map[string]any{
				"spiffeID":  "spiffe://spiffe.cilium/ns/" + namespace + "/sa/" + account,
				"parentID":  "spiffe://spiffe.cilium/ns/identity-system/sa/agent-custom",
				"selectors": []any{"k8s:ns:" + namespace, "k8s:sa:" + account},
			}, obj.Object["spec"], "workload parents follow the configured agent alias")
			require.Equal(t, crdManagedByValue, obj.GetLabels()[crdManagedByLabel])
			require.Equal(t, namespace, obj.GetLabels()[crdNamespaceLabel])
			require.Equal(t, namespace+"/"+account, obj.GetAnnotations()[crdIDAnnotation])
		}
	}
	require.Equal(t, "/ztunnel", DefaultSpireEntryConfig().ParentID, "HA parents must not mutate the Entry API defaults")
}

func TestClientRejectsInvalidHABootstrapEntries(t *testing.T) {
	log := hivetest.Logger(t)
	_, cs := k8sClient.NewFakeClientset(log)
	for _, bootstrap := range []string{" ", "{", "null", "[]", "{}",
		strings.Replace(testBootstrapConfig(t, "spiffe.cilium").BootstrapEntries, "k8s:sa:", "k8s:pod-name:", 1),
	} {
		t.Run(bootstrap, func(t *testing.T) {
			cfg := defaultClientConfig
			cfg.BootstrapEntries = bootstrap
			registration, err := NewClient(params{
				Logger: log, K8sClient: cs, Lifecycle: &cell.DefaultLifecycle{},
				ClientConfig: cfg, EntryConfig: DefaultSpireEntryConfig(),
				ZtunnelConfig: ztunnel.Config{EnableZTunnel: true, CAType: ztunnel.CATypeSpire},
			})
			require.Error(t, err)
			require.Nil(t, registration, "invalid input must not fall back to the Entry API")
		})
	}
}
