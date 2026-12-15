// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package reconciler

import (
	"context"
	"fmt"
	"iter"
	"log/slog"

	"github.com/cilium/cilium/pkg/endpoint"
	endpointapi "github.com/cilium/cilium/pkg/endpoint/api"
	"github.com/cilium/cilium/pkg/endpointmanager"
	"github.com/cilium/cilium/pkg/endpointstate"
	"github.com/cilium/cilium/pkg/k8s"
	"github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2alpha1"
	"github.com/cilium/cilium/pkg/k8s/resource"
	k8sTables "github.com/cilium/cilium/pkg/k8s/tables"
	"github.com/cilium/cilium/pkg/k8s/types"
	"github.com/cilium/cilium/pkg/logging/logfields"
	"github.com/cilium/cilium/pkg/option"
	"github.com/cilium/cilium/pkg/promise"
	"github.com/cilium/cilium/pkg/ztunnel/config"
	"github.com/cilium/cilium/pkg/ztunnel/table"
	"github.com/cilium/cilium/pkg/ztunnel/xds"
	"github.com/cilium/cilium/pkg/ztunnel/zds"

	"github.com/cilium/hive/cell"
	"github.com/cilium/statedb"
	"github.com/cilium/statedb/reconciler"
)

type params struct {
	cell.In

	Config                      config.Config
	DB                          *statedb.DB
	EnrolledNamespaceTable      statedb.RWTable[*table.EnrolledNamespace]
	Logger                      *slog.Logger
	Lifecycle                   cell.Lifecycle
	EndpointManager             endpointmanager.EndpointManager
	EndpointEnroller            zds.EndpointEnroller
	RestorerPromise             promise.Promise[endpointstate.Restorer]
	EndpointEventChannel        chan *xds.EndpointEvent
	CiliumEndpointResource      resource.Resource[*types.CiliumEndpoint]
	CiliumEndpointSliceResource resource.Resource[*v2alpha1.CiliumEndpointSlice]

	// Pods resolves the pods of restored endpoints before their regeneration
	// sets pod metadata. Without it, the initial snapshot waits for
	// regeneration to complete.
	Pods statedb.Table[k8sTables.LocalPod] `optional:"true"`

	// EndpointAPIFence holds back endpoint creation until the initial
	// snapshot is seeded.
	EndpointAPIFence endpointapi.Fence `optional:"true"`
}

type EnrollmentReconciler struct {
	db                          *statedb.DB
	logger                      *slog.Logger
	enrolledNamespaceTable      statedb.RWTable[*table.EnrolledNamespace]
	endpointManager             endpointmanager.EndpointManager
	endpointEnroller            zds.EndpointEnroller
	restorerPromise             promise.Promise[endpointstate.Restorer]
	endpointEventCh             chan *xds.EndpointEvent
	ciliumEndpointResource      resource.Resource[*types.CiliumEndpoint]
	ciliumEndpointSliceResource resource.Resource[*v2alpha1.CiliumEndpointSlice]
	pods                        statedb.Table[k8sTables.LocalPod]
	// seeded is closed once the initial snapshot is seeded.
	seeded chan struct{}
}

func NewEnrollmentReconciler(cfg params) reconciler.Operations[*table.EnrolledNamespace] {
	if !cfg.Config.EnableZTunnel {
		return nil
	}

	ops := &EnrollmentReconciler{
		logger:                      cfg.Logger,
		db:                          cfg.DB,
		enrolledNamespaceTable:      cfg.EnrolledNamespaceTable,
		endpointManager:             cfg.EndpointManager,
		endpointEnroller:            cfg.EndpointEnroller,
		restorerPromise:             cfg.RestorerPromise,
		endpointEventCh:             cfg.EndpointEventChannel,
		ciliumEndpointResource:      cfg.CiliumEndpointResource,
		ciliumEndpointSliceResource: cfg.CiliumEndpointSliceResource,
		pods:                        cfg.Pods,
		seeded:                      make(chan struct{}),
	}
	cfg.Lifecycle.Append(ops)
	// Hold back endpoint API requests, such as endpoint creation, until the
	// subscription exists. An endpoint created earlier is only enrolled
	// through the initial snapshot, which redirects its traffic to ztunnel
	// only when a ztunnel receives the snapshot, so its traffic bypasses
	// ztunnel until then. Without the pod table, the snapshot waits for the
	// regeneration of restored endpoints, which waits for this fence.
	if cfg.EndpointAPIFence != nil && cfg.Pods != nil {
		cfg.EndpointAPIFence.Add("ztunnel-enrollment", ops.waitForInitialSnapshot)
	}
	return ops
}

// waitForInitialSnapshot waits until the initial snapshot is seeded and new
// endpoints are enrolled as they are created.
func (ops *EnrollmentReconciler) waitForInitialSnapshot(ctx context.Context) error {
	select {
	case <-ops.seeded:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// emitEndpointEvents sends endpoint events for all CiliumEndpoints/CiliumEndpointSlices
// in the given namespace to the xDS server with the specified event type.
func (ops *EnrollmentReconciler) emitEndpointEvents(ctx context.Context, namespace string, eventType xds.EndpointEventType) error {
	if option.Config.EnableCiliumEndpointSlice {
		cesStore, err := ops.ciliumEndpointSliceResource.Store(ctx)
		if err != nil {
			return fmt.Errorf("failed to get CiliumEndpointSlice store: %w", err)
		}
		slices, err := cesStore.ByIndex(k8s.NamespaceIndex, namespace)
		if err != nil {
			return fmt.Errorf("failed to get CiliumEndpointSlices by namespace index: %w", err)
		}

		for _, ces := range slices {
			for _, coreCep := range ces.Endpoints {
				cep := k8s.ConvertCoreCiliumEndpointToTypesCiliumEndpoint(&coreCep, ces.Namespace)
				select {
				case ops.endpointEventCh <- &xds.EndpointEvent{
					Type:           eventType,
					CiliumEndpoint: cep,
				}:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		return nil
	}

	cepStore, err := ops.ciliumEndpointResource.Store(ctx)
	if err != nil {
		return fmt.Errorf("failed to get CiliumEndpoint store from K8sCiliumEndpointsWatcher: %w", err)
	}
	ceps, err := cepStore.ByIndex(k8s.NamespaceIndex, namespace)
	if err != nil {
		return fmt.Errorf("failed to get CiliumEndpoints by namespace index: %w", err)
	}
	for _, cep := range ceps {
		select {
		case ops.endpointEventCh <- &xds.EndpointEvent{
			Type:           eventType,
			CiliumEndpoint: cep,
		}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (ops *EnrollmentReconciler) Update(ctx context.Context, txn statedb.ReadTxn, rev statedb.Revision, ns *table.EnrolledNamespace) error {
	if err := ops.emitEndpointEvents(ctx, ns.Name, xds.CREATE); err != nil {
		return err
	}

	// Enroll all endpoints in this namespace
	endpoints := ops.endpointManager.GetEndpointsByNamespace(ns.Name)
	for _, ep := range endpoints {
		if ep.GetContainerNetnsPath() == "" || ops.isZtunnelPod(ep) {
			continue
		}
		err := ops.endpointEnroller.EnrollEndpoint(ep)
		if err != nil {
			ops.logger.Error("Failed to enroll endpoint to ztunnel",
				logfields.K8sNamespace, ns.Name,
				logfields.Pod, ep.K8sPodName,
				logfields.Error, err,
			)
			return err
		}
	}
	ops.logger.Info("Enrolled all endpoints in namespace", logfields.K8sNamespace, ns.Name)
	return nil
}

func (ops *EnrollmentReconciler) Delete(ctx context.Context, txn statedb.ReadTxn, rev statedb.Revision, ns *table.EnrolledNamespace) error {
	endpoints := ops.endpointManager.GetEndpointsByNamespace(ns.Name)
	for _, ep := range endpoints {
		if ep.GetContainerNetnsPath() == "" || ops.isZtunnelPod(ep) {
			continue
		}
		err := ops.endpointEnroller.DisenrollEndpoint(ep)
		if err != nil {
			ops.logger.Error("Failed to disenroll endpoint from ztunnel",
				logfields.K8sNamespace, ns.Name,
				logfields.Pod, ep.K8sPodName,
				logfields.Error, err,
			)
			return err
		}
	}

	if err := ops.emitEndpointEvents(ctx, ns.Name, xds.REMOVED); err != nil {
		return err
	}

	ops.logger.Info("Disenrolled all endpoints in namespace",
		logfields.K8sNamespace, ns.Name,
	)
	return nil
}

// Prune unexpected entries.
func (ops *EnrollmentReconciler) Prune(ctx context.Context, txn statedb.ReadTxn, objects iter.Seq2[*table.EnrolledNamespace, statedb.Revision]) error {
	return nil
}

var _ reconciler.Operations[*table.EnrolledNamespace] = &EnrollmentReconciler{}

// isZtunnelPod returns true if the endpoint is a ztunnel pod.
// This checks for the "app=ztunnel-cilium" label that is set on ztunnel pods,
// inspecting both Kubernetes pod metadata and Cilium security identity labels.
func (ops *EnrollmentReconciler) isZtunnelPod(ep *endpoint.Endpoint) bool {
	if pod := zds.PodForEndpoint(ep, ops.db, ops.pods); pod != nil {
		return zds.IsZtunnelPod(pod)
	}
	lbls := ep.GetLabels()
	if label, ok := lbls["k8s:app"]; ok {
		return label.Value == "ztunnel-cilium"
	}
	return false
}

// waitForRestoredEndpoints waits until restored endpoints are exposed by the
// endpoint manager and their pods can be resolved. Regeneration is not
// awaited: ztunnel only needs each endpoint's netns and pod identity, the
// datapath keeps running the restored programs meanwhile, and a ztunnel that
// reconnects after an agent restart is not ready until it gets the snapshot.
func (ops *EnrollmentReconciler) waitForRestoredEndpoints(ctx context.Context, restorer endpointstate.Restorer) error {
	if ops.pods == nil {
		if err := restorer.WaitForEndpointRestore(ctx); err != nil {
			return fmt.Errorf("failed to wait for endpoint restore: %w", err)
		}
		return nil
	}
	if err := restorer.WaitForEndpointRestoreWithoutRegeneration(ctx); err != nil {
		return fmt.Errorf("failed to wait for endpoint restore: %w", err)
	}
	_, podsInitialized := ops.pods.Initialized(ops.db.ReadTxn())
	select {
	case <-ctx.Done():
		return fmt.Errorf("failed to wait for pod table: %w", ctx.Err())
	case <-podsInitialized:
	}
	return nil
}

func (ops *EnrollmentReconciler) Start(ctx cell.HookContext) error {
	_, initialized := ops.enrolledNamespaceTable.Initialized(ops.db.ReadTxn())
	select {
	case <-ctx.Done():
		ops.logger.Info("Stopping reconciler")
		return nil
	case <-initialized:
	}
	ops.logger.Info("EnrolledNamespace table initialized")

	restorer, err := ops.restorerPromise.Await(ctx)
	if err != nil {
		return fmt.Errorf("failed to await restorer: %w", err)
	}
	// Wait for endpoint restore to complete before getting endpoints.
	// This is to ensure that we don't miss any endpoints that are restored from disk.
	if err := ops.waitForRestoredEndpoints(ctx, restorer); err != nil {
		return err
	}

	ops.endpointManager.Subscribe(ops)
	// Get endpoints for initial snapshot
	endpoints := ops.endpointManager.GetEndpoints()
	endpointsToEnroll := make([]*endpoint.Endpoint, 0, len(endpoints))
	for _, ep := range endpoints {
		epNamespace := ep.GetK8sNamespace()
		// If namespace is not enrolled or endpoint has no netns path or is ztunnel itself, skip
		if epNamespace == "" || ep.GetContainerNetnsPath() == "" || ops.isZtunnelPod(ep) {
			continue
		}
		// Check if namespace is enrolled
		txn := ops.db.ReadTxn()
		_, _, found := ops.enrolledNamespaceTable.Get(txn, table.EnrolledNamespaceByName(epNamespace))
		if !found {
			ops.logger.Info("Skipping enrollment of endpoint in unenrolled namespace",
				logfields.K8sNamespace, epNamespace,
				logfields.Pod, ep.K8sPodName,
			)
			continue
		}
		endpointsToEnroll = append(endpointsToEnroll, ep)
	}
	ops.endpointEnroller.SeedInitialSnapshot(endpointsToEnroll...)
	close(ops.seeded)
	ops.logger.Info("Enrollment reconciler initialized")
	return nil
}

func (ops *EnrollmentReconciler) Stop(cell.HookContext) error {
	ops.endpointManager.Unsubscribe(ops)
	ops.logger.Info("Stopping reconciler")
	return nil
}

func (ops *EnrollmentReconciler) EndpointCreated(ep *endpoint.Endpoint) {
	epNamespace := ep.GetK8sNamespace()
	// If namespace is not enrolled or endpoint has no netns path or is ztunnel itself, skip
	if epNamespace == "" || ep.GetContainerNetnsPath() == "" || ops.isZtunnelPod(ep) {
		return
	}
	// Check if namespace is enrolled
	txn := ops.db.ReadTxn()
	_, _, found := ops.enrolledNamespaceTable.Get(txn, table.EnrolledNamespaceByName(epNamespace))
	if !found {
		ops.logger.Debug("Skipping enrollment of endpoint in unenrolled namespace",
			logfields.K8sNamespace, epNamespace,
			logfields.Pod, ep.K8sPodName,
		)
		return
	}
	err := ops.endpointEnroller.EnrollEndpoint(ep)
	if err != nil {
		ops.logger.Error("Failed to enroll endpoint to ztunnel",
			logfields.K8sNamespace, epNamespace,
			logfields.Pod, ep.K8sPodName,
			logfields.Error, err,
		)
	}
}

func (ops *EnrollmentReconciler) EndpointDeleted(ep *endpoint.Endpoint, _ endpoint.DeleteConfig) {
	epNamespace := ep.GetK8sNamespace()
	// If namespace is not enrolled or endpoint has no netns path or is ztunnel itself, skip
	if epNamespace == "" || ep.GetContainerNetnsPath() == "" || ops.isZtunnelPod(ep) {
		return
	}
	// Check if namespace is enrolled
	txn := ops.db.ReadTxn()
	_, _, found := ops.enrolledNamespaceTable.Get(txn, table.EnrolledNamespaceByName(epNamespace))
	if !found {
		ops.logger.Debug("Skipping disenrollment of endpoint in unenrolled namespace",
			logfields.K8sNamespace, epNamespace,
			logfields.Pod, ep.K8sPodName,
		)
		return
	}
	err := ops.endpointEnroller.DisenrollEndpoint(ep)
	if err != nil {
		ops.logger.Error("Failed to disenroll endpoint from ztunnel",
			logfields.K8sNamespace, epNamespace,
			logfields.Pod, ep.K8sPodName,
			logfields.Error, err,
		)
	}
}

func (ops *EnrollmentReconciler) EndpointRestored(ep *endpoint.Endpoint) {}

var _ cell.HookInterface = &EnrollmentReconciler{}
var _ endpointmanager.Subscriber = &EnrollmentReconciler{}
