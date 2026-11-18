// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package spire

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"github.com/cilium/hive/cell"
	"github.com/spf13/pflag"
	"github.com/spiffe/spire-api-sdk/proto/spire/api/types"

	ztunnel "github.com/cilium/cilium/operator/pkg/ztunnel/config"
	k8sClient "github.com/cilium/cilium/pkg/k8s/client"
)

const parentID = "/ztunnel"

const HAEnabledFlag = "mesh-auth-spire-ha-enabled"

// DefaultSpireEntryConfig returns the ztunnel SPIRE entry configuration.
func DefaultSpireEntryConfig() SpireEntryConfig {
	return SpireEntryConfig{
		ParentID:      parentID,
		PathFunc:      ztunnel.SpiffeIDPathFunc,
		SelectorsFunc: ztunnel.SpiffeIDSelectorsFunc,
	}
}

// Cell is the cell for the SPIRE client.
var Cell = cell.Module(
	"spire-client",
	"Spire Server API Client",
	cell.Config(defaultClientConfig),
	cell.ProvidePrivate(func() fs.FS { return os.DirFS("/etc/cilium/spire-bootstrap") }),
	cell.Provide(DefaultSpireEntryConfig),
	cell.Provide(NewClient),
)

// ClientConfig contains the configuration for the SPIRE client.
type ClientConfig struct {
	SpireAgentSocketPath         string        `mapstructure:"mesh-auth-spire-agent-socket"`
	SpireServerAddress           string        `mapstructure:"mesh-auth-spire-server-address"`
	SpireServerConnectionTimeout time.Duration `mapstructure:"mesh-auth-spire-server-connection-timeout"`
	SpiffeTrustDomain            string        `mapstructure:"mesh-auth-spiffe-trust-domain"`
	HAEnabled                    bool          `mapstructure:"mesh-auth-spire-ha-enabled"`
}

var defaultClientConfig = ClientConfig{
	SpireAgentSocketPath:         "/run/spire/sockets/agent/agent.sock",
	SpireServerAddress:           "spire-server.spire.svc:8081",
	SpireServerConnectionTimeout: 10 * time.Second,
	SpiffeTrustDomain:            "spiffe.cilium",
}

// Flags adds the flags used by ClientConfig.
func (cfg ClientConfig) Flags(flags *pflag.FlagSet) {
	flags.String("mesh-auth-spire-agent-socket",
		cfg.SpireAgentSocketPath,
		"The path for the SPIRE admin agent Unix socket.")
	flags.String("mesh-auth-spire-server-address",
		cfg.SpireServerAddress,
		"SPIRE server endpoint.")
	flags.Duration("mesh-auth-spire-server-connection-timeout",
		cfg.SpireServerConnectionTimeout,
		"SPIRE server connection timeout.")
	flags.String("mesh-auth-spiffe-trust-domain",
		cfg.SpiffeTrustDomain,
		"The trust domain for the SPIFFE identity.")
	flags.Bool(HAEnabledFlag, cfg.HAEnabled,
		"Enable SPIRE HA registration for ztunnel with the SPIRE CA. The elected operator reads the ClusterStaticEntry CRD and the agent and ztunnel bootstrap entries from mounted YAML files.")
}

type params struct {
	cell.In

	Logger         *slog.Logger
	K8sClient      k8sClient.Clientset
	Lifecycle      cell.Lifecycle
	ClientConfig   ClientConfig
	BootstrapFiles fs.FS
	EntryConfig    SpireEntryConfig
	ZtunnelConfig  ztunnel.Config
}

// SpireEntryConfig contains the configuration for ztunnel SPIRE entry generation.
type SpireEntryConfig struct {
	ParentID      string
	PathFunc      func(string) string
	SelectorsFunc func(string) []*types.Selector
}

func (cfg SpireEntryConfig) entry(trustDomain, id string) *types.Entry {
	return &types.Entry{
		SpiffeId: &types.SPIFFEID{
			TrustDomain: trustDomain,
			Path:        cfg.PathFunc(id),
		},
		ParentId: &types.SPIFFEID{
			TrustDomain: trustDomain,
			Path:        cfg.ParentID,
		},
		Selectors: cfg.SelectorsFunc(id),
	}
}

// SpireClient registers individual identities with the selected backend.
// Successful mutations acknowledge backend acceptance, not convergence of all
// SPIRE servers. Initialized reports backend initialization only.
//
// List is intentionally excluded: SPIRE entry IDs and Kubernetes resource names
// are not interchangeable with logical ServiceAccount identities.
type SpireClient interface {
	Upsert(context.Context, string) error
	UpsertBatch(context.Context, []string) error
	Delete(context.Context, string) error
	DeleteBatch(context.Context, []string) error
	Initialized() <-chan struct{}
}

// ServiceAccountPruner is an optional capability for ownership-scoped cleanup.
// An empty namespace selects all owned registrations. keep must consult current,
// initialized inventories; it is called immediately before each deletion.
type ServiceAccountPruner interface {
	Prune(ctx context.Context, namespace string, keep func(id string) bool) error
}

// NewClient creates a SPIRE registration client for ztunnel namespace enrollment.
func NewClient(params params) (SpireClient, error) {
	if !params.ZtunnelConfig.UseSpireCA() {
		if params.ClientConfig.HAEnabled {
			return nil, fmt.Errorf("%s requires enable-ztunnel and ztunnel-ca-type=spire", HAEnabledFlag)
		}
		return nil, nil
	}

	if params.ClientConfig.HAEnabled {
		client, err := newCRDClient(params)
		if err != nil {
			return nil, err
		}
		return client, nil
	}

	return newEntryClient(params), nil
}
