// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package cmd

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/cilium/hive/cell"
	"github.com/cilium/hive/hivetest"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apiextensionstyped "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	ztunnelconfig "github.com/cilium/cilium/operator/pkg/ztunnel/config"
	"github.com/cilium/cilium/operator/pkg/ztunnel/spire"
	bgpconfig "github.com/cilium/cilium/pkg/bgp/config"
	"github.com/cilium/cilium/pkg/hive"
	"github.com/cilium/cilium/pkg/k8s/apis"
	"github.com/cilium/cilium/pkg/k8s/client"
	clienttest "github.com/cilium/cilium/pkg/k8s/client/testutils"
	networkdriverconfig "github.com/cilium/cilium/pkg/networkdriver/config"
	"github.com/cilium/cilium/pkg/option"
)

func TestSpireHAFlagWithoutBootstrapFiles(t *testing.T) {
	const flag = "--" + spire.HAEnabledFlag
	for _, tt := range []struct {
		name string
		args []string
		ha   bool
	}{
		{"omitted", nil, false},
		{"explicit false", []string{flag + "=false"}, false},
		{"enabled", []string{flag}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CILIUM_MESH_AUTH_SPIRE_HA_ENABLED", "")
			log := hivetest.Logger(t)
			_, cs := clienttest.NewFakeClientset(log)
			var registration spire.SpireClient
			h := hive.New(
				cell.Decorate(func() fs.FS { return fstest.MapFS{} }, spire.Cell),
				cell.Config(ztunnelconfig.DefaultConfig),
				cell.Provide(func() client.Clientset { return cs }),
				cell.Invoke(func(c spire.SpireClient) { registration = c }),
			)
			h.Viper().Set("enable-ztunnel", true)
			h.Viper().Set("ztunnel-ca-type", "spire")
			cmd := NewOperatorCmd(h)
			require.NoError(t, cmd.ParseFlags(tt.args))
			err := h.Populate(log)
			if tt.ha {
				require.ErrorContains(t, err, "clusterstaticentries.yaml")
				require.Nil(t, registration)
				return
			}
			require.NoError(t, err)
			require.IsType(t, &spire.EntryClient{}, registration)
		})
	}
}

type haLeaderClientset struct {
	client.Clientset
	config     *rest.Config
	extensions *apiextensionsfake.Clientset
}

func (c haLeaderClientset) RestConfig() *rest.Config { return c.config }
func (c haLeaderClientset) ApiextensionsV1() apiextensionstyped.ApiextensionsV1Interface {
	return c.extensions.ApiextensionsV1()
}

func TestSpireHAStartsOnlyAsLeaderWithCiliumCRDCreationSkipped(t *testing.T) {
	log := hivetest.Logger(t)
	extensions := apiextensionsfake.NewSimpleClientset()
	extensions.PrependReactor("create", "customresourcedefinitions", func(action k8stesting.Action) (bool, runtime.Object, error) {
		crd := action.(k8stesting.CreateAction).GetObject().(*apiextensionsv1.CustomResourceDefinition)
		require.Equal(t, "clusterstaticentries.spire.spiffe.io", crd.Name)
		crd.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{
			{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue},
		}
		return false, nil, nil
	})
	alias := "spiffe://spiffe.cilium/ns/cilium-spire/sa/spire-agent"
	specs := map[string]map[string]any{
		"agent": {
			"spiffeID": alias, "parentID": "spiffe://spiffe.cilium/spire/server",
			"selectors": []string{"k8s_psat:cluster:default", "k8s_psat:agent_ns:cilium-spire", "k8s_psat:agent_sa:spire-agent"},
		},
		"ztunnel": {
			"spiffeID": "spiffe://spiffe.cilium/ztunnel", "parentID": alias,
			"selectors": []string{"k8s:ns:kube-system", "k8s:sa:ztunnel-cilium"},
		},
	}
	crd, err := os.ReadFile("../../install/kubernetes/cilium/files/spire/bootstrap/clusterstaticentries.yaml")
	require.NoError(t, err)
	files := fstest.MapFS{"clusterstaticentries.yaml": {Data: crd}}
	for role, spec := range specs {
		data, err := yaml.Marshal(map[string]any{
			"apiVersion": "spire.spiffe.io/v1alpha1", "kind": "ClusterStaticEntry",
			"metadata": map[string]any{"name": "spire-bootstrap-" + role}, "spec": spec,
		})
		require.NoError(t, err)
		files[role+".yaml"] = &fstest.MapFile{Data: data}
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("matching bootstraps must not be changed: %s", r.Method)
			http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/apis/spire.spiffe.io/v1alpha1/clusterstaticentries/")
		for role, spec := range specs {
			if name == "spire-bootstrap-"+role {
				w.Header().Set("Content-Type", "application/json")
				err := json.NewEncoder(w).Encode(map[string]any{
					"apiVersion": "spire.spiffe.io/v1alpha1", "kind": "ClusterStaticEntry",
					"metadata": map[string]any{"name": name, "labels": map[string]any{
						"app.kubernetes.io/managed-by": "cilium-operator-spire-bootstrap",
					}},
					"spec": spec,
				})
				if err != nil {
					t.Errorf("encode bootstrap: %v", err)
				}
				return
			}
		}
		http.Error(w, "unexpected bootstrap", http.StatusNotFound)
	}))
	defer server.Close()
	_, fake := clienttest.NewFakeClientset(log)
	var leader *LeaderLifecycle
	var registration spire.SpireClient
	h := hive.New(
		cell.Provide(func() client.Clientset {
			return haLeaderClientset{Clientset: fake, config: &rest.Config{Host: server.URL}, extensions: extensions}
		}),
		cell.Provide(func() *option.DaemonConfig { return &option.DaemonConfig{} }),
		cell.Config(bgpconfig.DefaultConfig),
		cell.Config(networkdriverconfig.DefaultConfig),
		cell.Config(ztunnelconfig.DefaultConfig),
		WithLeaderLifecycle(
			apis.RegisterCRDsCell,
			cell.Decorate(func() fs.FS { return files }, spire.Cell),
			cell.Invoke(func(lc *LeaderLifecycle, c spire.SpireClient) { leader, registration = lc, c }),
		),
	)
	h.Viper().Set("skip-crd-creation", true)
	h.Viper().Set("enable-ztunnel", true)
	h.Viper().Set("ztunnel-ca-type", "spire")
	h.Viper().Set(spire.HAEnabledFlag, true)
	require.NoError(t, h.Start(log, t.Context()))
	require.Empty(t, extensions.Actions(), "followers must not install any CRDs")
	require.Zero(t, requests.Load(), "followers must not query or create bootstrap intent")
	select {
	case <-registration.Initialized():
		t.Fatal("follower must not release workload reconciliation")
	default:
	}
	require.NoError(t, leader.Start(log, t.Context()))
	<-registration.Initialized()
	require.EqualValues(t, 2, requests.Load())
	for _, action := range extensions.Actions() {
		switch action := action.(type) {
		case k8stesting.GetAction:
			require.Equal(t, "clusterstaticentries.spire.spiffe.io", action.GetName())
		case k8stesting.CreateAction:
			require.Equal(t, "clusterstaticentries.spire.spiffe.io", action.GetObject().(*apiextensionsv1.CustomResourceDefinition).Name)
		default:
			t.Fatalf("unexpected CRD mutation: %v", action)
		}
	}
	require.NoError(t, leader.Stop(log, t.Context()))
	require.NoError(t, h.Stop(log, t.Context()))
}
