// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package ztunnel

import (
	"context"
	"iter"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cilium/hive/cell"
	"github.com/cilium/hive/hivetest"
	"github.com/cilium/statedb"
	"github.com/cilium/statedb/reconciler"
	"github.com/stretchr/testify/require"

	"github.com/cilium/cilium/operator/pkg/ztunnel/config"
	"github.com/cilium/cilium/operator/pkg/ztunnel/spire"
	"github.com/cilium/cilium/pkg/hive"
	"github.com/cilium/cilium/pkg/ztunnel/table"
)

type nonPruningClient struct{}

func (nonPruningClient) Upsert(context.Context, string) error        { return nil }
func (nonPruningClient) UpsertBatch(context.Context, []string) error { return nil }
func (nonPruningClient) Delete(context.Context, string) error        { return nil }
func (nonPruningClient) DeleteBatch(context.Context, []string) error { return nil }
func (nonPruningClient) Initialized() <-chan struct{}                { return nil }

type pruningClient struct{ nonPruningClient }

func (pruningClient) Prune(context.Context, string, func(string) bool) error { return nil }

type sweepCounter struct{ sweeps atomic.Int32 }

func (*sweepCounter) Update(context.Context, statedb.ReadTxn, statedb.Revision, *table.EnrolledNamespace) error {
	return nil
}

func (*sweepCounter) Delete(context.Context, statedb.ReadTxn, statedb.Revision, *table.EnrolledNamespace) error {
	return nil
}

func (c *sweepCounter) Prune(context.Context, statedb.ReadTxn, iter.Seq2[*table.EnrolledNamespace, statedb.Revision]) error {
	c.sweeps.Add(1)
	return nil
}

func TestEnrollmentReconciler_GlobalSweepSchedule(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client spire.SpireClient
		sweeps []int32 // observed 5, 15, and 25 seconds after startup
	}{
		// The CRD backend is swept once the desired state is initialized and
		// then every 10 seconds.
		{"CRD backend", pruningClient{}, []int32{1, 2, 3}},
		// Entry API registrations have no ownership-scoped cleanup.
		{"Entry API backend", nonPruningClient{}, []int32{0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ops := &sweepCounter{}
				h := hive.New(cell.Module("ztunnel-test", "ZTunnel sweep test",
					cell.Provide(
						table.NewEnrolledNamespacesTable,
						func() config.Config {
							return config.Config{EnableZTunnel: true, CAType: config.CATypeSpire}
						},
						func() reconciler.Operations[*table.EnrolledNamespace] { return ops },
						func() spire.SpireClient { return tc.client },
					),
					cell.Invoke(registerEnrollmentReconciler),
				))
				log := hivetest.Logger(t)
				require.NoError(t, h.Start(log, t.Context()))
				t.Cleanup(func() { require.NoError(t, h.Stop(log, context.Background())) })
				for _, want := range tc.sweeps {
					time.Sleep(5 * time.Second)
					synctest.Wait()
					require.Equal(t, want, ops.sweeps.Load())
					time.Sleep(5 * time.Second)
				}
			})
		})
	}
}
