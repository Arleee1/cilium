// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package reconciler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cilium/hive/cell"
	"github.com/cilium/hive/hivetest"
	"github.com/cilium/statedb"
	"github.com/cilium/statedb/reconciler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/cache"

	"github.com/cilium/cilium/pkg/endpoint"
	"github.com/cilium/cilium/pkg/endpointstate"
	"github.com/cilium/cilium/pkg/identity"
	"github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2alpha1"
	"github.com/cilium/cilium/pkg/k8s/resource"
	slim_corev1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/api/core/v1"
	slim_metav1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/apis/meta/v1"
	k8sTables "github.com/cilium/cilium/pkg/k8s/tables"
	"github.com/cilium/cilium/pkg/k8s/types"
	"github.com/cilium/cilium/pkg/labels"
	"github.com/cilium/cilium/pkg/option"
	"github.com/cilium/cilium/pkg/promise"
	testendpointmanager "github.com/cilium/cilium/pkg/testutils/endpointmanager"
	"github.com/cilium/cilium/pkg/ztunnel/config"
	"github.com/cilium/cilium/pkg/ztunnel/table"
	"github.com/cilium/cilium/pkg/ztunnel/xds"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MockEndpointEnroller is a mock implementation of zds.EndpointEnroller.
// It tracks enrollment operations for testing purposes.
type MockEndpointEnroller struct {
	enrolledEndpoints map[uint16]*endpoint.Endpoint
	disenrolledIDs    []uint16
	enrollErr         error
	disenrollErr      error
}

// NewMockEndpointEnroller creates a new mock endpoint enroller.
func NewMockEndpointEnroller() *MockEndpointEnroller {
	return &MockEndpointEnroller{
		enrolledEndpoints: make(map[uint16]*endpoint.Endpoint),
		disenrolledIDs:    []uint16{},
	}
}

// EnrollEndpoint enrolls an endpoint to ztunnel.
func (m *MockEndpointEnroller) EnrollEndpoint(ep *endpoint.Endpoint) error {
	if m.enrollErr != nil {
		return m.enrollErr
	}
	m.enrolledEndpoints[ep.ID] = ep
	return nil
}

// DisenrollEndpoint disenrolls an endpoint from ztunnel.
func (m *MockEndpointEnroller) DisenrollEndpoint(ep *endpoint.Endpoint) error {
	if m.disenrollErr != nil {
		return m.disenrollErr
	}
	delete(m.enrolledEndpoints, ep.ID)
	m.disenrolledIDs = append(m.disenrolledIDs, ep.ID)
	return nil
}

// SeedInitialSnapshot sends an initial snapshot of endpoints to ztunnel.
func (m *MockEndpointEnroller) SeedInitialSnapshot(endpoints ...*endpoint.Endpoint) {
	for _, ep := range endpoints {
		m.enrolledEndpoints[ep.ID] = ep
	}
}

// MockRestorer is a mock implementation of endpointstate.Restorer.
type MockRestorer struct {
	waitErr error
}

func (m *MockRestorer) WaitForEndpointRestore(ctx context.Context) error {
	return m.waitErr
}

func (m *MockRestorer) WaitForEndpointRestoreWithoutRegeneration(ctx context.Context) error {
	return m.waitErr
}

func (m *MockRestorer) WaitForInitialPolicy(ctx context.Context) error {
	return m.waitErr
}

var _ endpointstate.Restorer = &MockRestorer{}

// MockCiliumEndpointResource is a mock implementation of resource.Resource[*types.CiliumEndpoint].
type MockCiliumEndpointResource struct {
	store    *MockCiliumEndpointStore
	storeErr error
}

func (m *MockCiliumEndpointResource) Store(ctx context.Context) (resource.Store[*types.CiliumEndpoint], error) {
	if m.storeErr != nil {
		return nil, m.storeErr
	}
	return m.store, nil
}

func (m *MockCiliumEndpointResource) Observe(ctx context.Context, next func(resource.Event[*types.CiliumEndpoint]), complete func(error)) {
	panic("MockCiliumEndpointResource.Observe not implemented")
}

func (m *MockCiliumEndpointResource) Events(ctx context.Context, opts ...resource.EventsOpt) <-chan resource.Event[*types.CiliumEndpoint] {
	panic("MockCiliumEndpointResource.Events not implemented")
}

// MockCiliumEndpointStore is a mock implementation of resource.Store[*types.CiliumEndpoint].
type MockCiliumEndpointStore struct {
	endpoints map[string]*types.CiliumEndpoint
}

func (m *MockCiliumEndpointStore) List() []*types.CiliumEndpoint {
	panic("MockCiliumEndpointStore.List not implemented")
}

func (m *MockCiliumEndpointStore) Get(obj *types.CiliumEndpoint) (*types.CiliumEndpoint, bool, error) {
	panic("MockCiliumEndpointStore.Get not implemented")
}

func (m *MockCiliumEndpointStore) GetByKey(key resource.Key) (*types.CiliumEndpoint, bool, error) {
	panic("MockCiliumEndpointStore.GetByKey not implemented")
}

func (m *MockCiliumEndpointStore) ByIndex(index string, key string) ([]*types.CiliumEndpoint, error) {
	var result []*types.CiliumEndpoint
	for _, ep := range m.endpoints {
		if ep.Namespace == key {
			result = append(result, ep)
		}
	}
	return result, nil
}

func (m *MockCiliumEndpointStore) IndexKeys(indexName, indexedValue string) ([]string, error) {
	panic("MockCiliumEndpointStore.IndexKeys not implemented")
}

func (m *MockCiliumEndpointStore) IterKeys() resource.KeyIter {
	panic("MockCiliumEndpointStore.IterKeys not implemented")
}

func (m *MockCiliumEndpointStore) CacheStore() cache.Store {
	panic("MockCiliumEndpointStore.CacheStore not implemented")
}

// MockCiliumEndpointSliceResource is a mock implementation of resource.Resource[*v2alpha1.CiliumEndpointSlice].
type MockCiliumEndpointSliceResource struct {
	store    *MockCiliumEndpointSliceStore
	storeErr error
}

func (m *MockCiliumEndpointSliceResource) Store(ctx context.Context) (resource.Store[*v2alpha1.CiliumEndpointSlice], error) {
	if m.storeErr != nil {
		return nil, m.storeErr
	}
	return m.store, nil
}

func (m *MockCiliumEndpointSliceResource) Observe(ctx context.Context, next func(resource.Event[*v2alpha1.CiliumEndpointSlice]), complete func(error)) {
	panic("MockCiliumEndpointSliceResource.Observe not implemented")
}

func (m *MockCiliumEndpointSliceResource) Events(ctx context.Context, opts ...resource.EventsOpt) <-chan resource.Event[*v2alpha1.CiliumEndpointSlice] {
	panic("MockCiliumEndpointSliceResource.Events not implemented")
}

// MockCiliumEndpointSliceStore is a mock implementation of resource.Store[*v2alpha1.CiliumEndpointSlice].
type MockCiliumEndpointSliceStore struct {
	slices map[string]*v2alpha1.CiliumEndpointSlice
}

func (m *MockCiliumEndpointSliceStore) List() []*v2alpha1.CiliumEndpointSlice {
	panic("MockCiliumEndpointSliceStore.List not implemented")
}

func (m *MockCiliumEndpointSliceStore) Get(key *v2alpha1.CiliumEndpointSlice) (*v2alpha1.CiliumEndpointSlice, bool, error) {
	panic("MockCiliumEndpointSliceStore.Get not implemented")
}

func (m *MockCiliumEndpointSliceStore) GetByKey(key resource.Key) (*v2alpha1.CiliumEndpointSlice, bool, error) {
	panic("MockCiliumEndpointStore.GetByKey not implemented")
}

func (m *MockCiliumEndpointSliceStore) ByIndex(index string, key string) ([]*v2alpha1.CiliumEndpointSlice, error) {
	var result []*v2alpha1.CiliumEndpointSlice
	for _, s := range m.slices {
		if s.Namespace == key {
			result = append(result, s)
		}
	}
	return result, nil
}

func (m *MockCiliumEndpointSliceStore) IndexKeys(indexName, indexedValue string) ([]string, error) {
	panic("MockCiliumEndpointStore.IndexKeys not implemented")
}

func (m *MockCiliumEndpointSliceStore) IterKeys() resource.KeyIter {
	panic("MockCiliumEndpointStore.IterKeys not implemented")
}

func (m *MockCiliumEndpointSliceStore) CacheStore() cache.Store {
	panic("MockCiliumEndpointSliceStore.CacheStore not implemented")
}

var _ resource.Store[*types.CiliumEndpoint] = &MockCiliumEndpointStore{}
var _ resource.Store[*v2alpha1.CiliumEndpointSlice] = &MockCiliumEndpointSliceStore{}

// createTestEndpoint creates a test endpoint with the given parameters.
func createTestEndpoint(id uint16, namespace, podName, netnsPath string) *endpoint.Endpoint {
	return createTestEndpointWithLabels(id, namespace, podName, netnsPath, nil)
}

// createTestEndpointWithLabels creates a test endpoint with the given parameters and labels.
func createTestEndpointWithLabels(id uint16, namespace, podName, netnsPath string, lbls labels.Labels) *endpoint.Endpoint {
	ep := &endpoint.Endpoint{
		ID:           id,
		K8sNamespace: namespace,
		K8sPodName:   podName,
	}
	ep.SetContainerNetnsPath(netnsPath)
	if lbls != nil {
		ep.SecurityIdentity = identity.NewIdentity(identity.NumericIdentity(id), lbls)
	}
	return ep
}

// setupTest creates a test environment with mock dependencies and returns
// the database, table, mocks, and reconciler instance.
func setupTest(t *testing.T) (*statedb.DB, statedb.RWTable[*table.EnrolledNamespace], *testendpointmanager.MockEndpointManager, *MockEndpointEnroller, *EnrollmentReconciler, chan *xds.EndpointEvent) {
	db := statedb.New()
	tbl, err := table.NewEnrolledNamespacesTable(db)
	require.NoError(t, err)

	logger := hivetest.Logger(t)

	mockEpMgr := testendpointmanager.NewMockEndpointManager()
	mockEnroller := NewMockEndpointEnroller()
	endpointEventCh := make(chan *xds.EndpointEvent, 100)

	mockCEPResource := &MockCiliumEndpointResource{
		store: &MockCiliumEndpointStore{
			endpoints: make(map[string]*types.CiliumEndpoint),
		},
	}

	mockCESResource := &MockCiliumEndpointSliceResource{
		store: &MockCiliumEndpointSliceStore{
			slices: make(map[string]*v2alpha1.CiliumEndpointSlice),
		},
	}

	// Create a promise that resolves immediately with a mock restorer.
	restorer, restorerPromise := promise.New[endpointstate.Restorer]()
	restorer.Resolve(&MockRestorer{})

	// hivetest.Lifecycle automatically calls Start() when Append() is invoked,
	// and queues Stop() for test cleanup.
	lc := hivetest.Lifecycle(t)

	ops := NewEnrollmentReconciler(params{
		Config:                      config.Config{EnableZTunnel: true},
		DB:                          db,
		EnrolledNamespaceTable:      tbl,
		Logger:                      logger,
		Lifecycle:                   lc,
		EndpointManager:             mockEpMgr,
		EndpointEnroller:            mockEnroller,
		RestorerPromise:             restorerPromise,
		EndpointEventChannel:        endpointEventCh,
		CiliumEndpointResource:      mockCEPResource,
		CiliumEndpointSliceResource: mockCESResource,
	})

	reconcilerOps := ops.(*EnrollmentReconciler)

	return db, tbl, mockEpMgr, mockEnroller, reconcilerOps, endpointEventCh
}

// drainEndpointEvents drains the endpoint event channel and verifies the expected
// count and event type.
func drainEndpointEvents(t *testing.T, ch <-chan *xds.EndpointEvent, expectedCount int, expectedType xds.EndpointEventType) {
	t.Helper()
	var events []*xds.EndpointEvent
	require.Eventually(t, func() bool {
		for {
			select {
			case event := <-ch:
				events = append(events, event)
			default:
				return len(events) >= expectedCount
			}
		}
	}, time.Second, 10*time.Millisecond, "expected %d endpoint events, got %d", expectedCount, len(events))

	require.Len(t, events, expectedCount, "unexpected number of endpoint events")
	for _, event := range events {
		assert.Equal(t, expectedType, event.Type)
	}
}

// TestEnrollmentReconciler_Update tests the Update operation of the reconciler,
// which enrolls all endpoints in a namespace when that namespace is enrolled.
func TestEnrollmentReconciler_Update(t *testing.T) {
	tests := []struct {
		name                      string
		namespace                 string
		endpoints                 []*endpoint.Endpoint
		enableCiliumEndpointSlice bool
		ciliumEndpoints           map[string]*types.CiliumEndpoint
		ciliumEndpointSlices      map[string]*v2alpha1.CiliumEndpointSlice
		enrollErr                 error
		expectedEnrolled          int
		expectedEndpointEvents    int
		expectedError             bool
	}{
		{
			name:      "enroll endpoints in namespace",
			namespace: "test-ns",
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
				createTestEndpoint(2, "test-ns", "pod-2", "/var/run/netns/test2"),
			},
			expectedEnrolled:       2,
			expectedEndpointEvents: 0,
			expectedError:          false,
		},
		{
			name:      "skip endpoints without netns path",
			namespace: "test-ns",
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
				createTestEndpoint(2, "test-ns", "pod-2", ""),
			},
			expectedEnrolled:       1,
			expectedEndpointEvents: 0,
			expectedError:          false,
		},
		{
			name:      "skip ztunnel endpoints",
			namespace: "test-ns",
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
				createTestEndpointWithLabels(2, "test-ns", "ztunnel-cilium-abc", "/var/run/netns/test2", labels.Labels{
					"k8s:app": labels.NewLabel("app", "ztunnel-cilium", labels.LabelSourceK8s),
				}),
			},
			expectedEnrolled:       1,
			expectedEndpointEvents: 0,
			expectedError:          false,
		},
		{
			name:      "enrollment error",
			namespace: "test-ns",
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
			},
			enrollErr:              errors.New("enrollment failed"),
			expectedEnrolled:       0,
			expectedEndpointEvents: 0,
			expectedError:          true,
		},
		{
			name:             "no endpoints in namespace",
			namespace:        "empty-ns",
			endpoints:        []*endpoint.Endpoint{},
			expectedEnrolled: 0,
			expectedError:    false,
		},
		{
			name:                      "enroll with CiliumEndpoint resources",
			namespace:                 "test-ns",
			enableCiliumEndpointSlice: false,
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
			},
			ciliumEndpoints: map[string]*types.CiliumEndpoint{
				"test-ns/cep-1": {
					ObjectMeta: slim_metav1.ObjectMeta{
						Name:      "cep-1",
						Namespace: "test-ns",
					},
				},
				"test-ns/cep-2": {
					ObjectMeta: slim_metav1.ObjectMeta{
						Name:      "cep-2",
						Namespace: "test-ns",
					},
				},
			},
			expectedEnrolled:       1,
			expectedEndpointEvents: 2,
			expectedError:          false,
		},
		{
			name:                      "enroll with CiliumEndpointSlice resources",
			namespace:                 "test-ns",
			enableCiliumEndpointSlice: true,
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
			},
			ciliumEndpointSlices: map[string]*v2alpha1.CiliumEndpointSlice{
				"test-ns/ces-1": {
					ObjectMeta: v1.ObjectMeta{
						Name: "ces-1",
					},
					Namespace: "test-ns",
					Endpoints: []v2alpha1.CoreCiliumEndpoint{
						{
							Name: "pod-1",
						},
						{
							Name: "pod-2",
						},
					},
				},
			},
			expectedEnrolled:       1,
			expectedEndpointEvents: 2,
			expectedError:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Save and restore the original option value
			originalEnableCES := option.Config.EnableCiliumEndpointSlice
			defer func() {
				option.Config.EnableCiliumEndpointSlice = originalEnableCES
			}()
			option.Config.EnableCiliumEndpointSlice = tt.enableCiliumEndpointSlice
			db, _, mockEpMgr, mockEnroller, ops, endpointEventCh := setupTest(t)

			// Setup CiliumEndpoint or CiliumEndpointSlice resources
			if tt.ciliumEndpoints != nil {
				mockCEPStore := ops.ciliumEndpointResource.(*MockCiliumEndpointResource).store
				mockCEPStore.endpoints = tt.ciliumEndpoints
			}
			if tt.ciliumEndpointSlices != nil {
				mockCESStore := ops.ciliumEndpointSliceResource.(*MockCiliumEndpointSliceResource).store
				mockCESStore.slices = tt.ciliumEndpointSlices
			}

			mockEpMgr.Endpoints = tt.endpoints
			mockEnroller.enrollErr = tt.enrollErr

			ns := &table.EnrolledNamespace{
				Name:   tt.namespace,
				Status: reconciler.StatusPending(),
			}

			err := ops.Update(context.Background(), db.ReadTxn(), 1, ns)
			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			assert.Len(t, mockEnroller.enrolledEndpoints, tt.expectedEnrolled)
			drainEndpointEvents(t, endpointEventCh, tt.expectedEndpointEvents, xds.CREATE)
		})
	}
}

// TestEnrollmentReconciler_Delete tests the Delete operation of the reconciler,
// which disenrolls all endpoints in a namespace when that namespace is unenrolled.
func TestEnrollmentReconciler_Delete(t *testing.T) {
	tests := []struct {
		name                      string
		namespace                 string
		endpoints                 []*endpoint.Endpoint
		enableCiliumEndpointSlice bool
		ciliumEndpoints           map[string]*types.CiliumEndpoint
		ciliumEndpointSlices      map[string]*v2alpha1.CiliumEndpointSlice
		disenrollErr              error
		expectedDisenrolled       int
		expectedEndpointEvents    int
		expectedError             bool
	}{
		{
			name:      "disenroll endpoints in namespace",
			namespace: "test-ns",
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
				createTestEndpoint(2, "test-ns", "pod-2", "/var/run/netns/test2"),
			},
			expectedDisenrolled:    2,
			expectedEndpointEvents: 0,
			expectedError:          false,
		},
		{
			name:      "skip endpoints without netns path",
			namespace: "test-ns",
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
				createTestEndpoint(2, "test-ns", "pod-2", ""),
			},
			expectedDisenrolled:    1,
			expectedEndpointEvents: 0,
			expectedError:          false,
		},
		{
			name:      "skip ztunnel endpoints",
			namespace: "test-ns",
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
				createTestEndpointWithLabels(2, "test-ns", "ztunnel-cilium-xyz", "/var/run/netns/test2", labels.Labels{
					"k8s:app": labels.NewLabel("app", "ztunnel-cilium", labels.LabelSourceK8s),
				}),
			},
			expectedDisenrolled:    1,
			expectedEndpointEvents: 0,
			expectedError:          false,
		},
		{
			name:      "disenrollment error",
			namespace: "test-ns",
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
			},
			disenrollErr:           errors.New("disenrollment failed"),
			expectedDisenrolled:    0,
			expectedEndpointEvents: 0,
			expectedError:          true,
		},
		{
			name:                      "disenroll with CiliumEndpoint resources",
			namespace:                 "test-ns",
			enableCiliumEndpointSlice: false,
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
			},
			ciliumEndpoints: map[string]*types.CiliumEndpoint{
				"test-ns/cep-1": {
					ObjectMeta: slim_metav1.ObjectMeta{
						Name:      "cep-1",
						Namespace: "test-ns",
					},
				},
			},
			expectedDisenrolled:    1,
			expectedEndpointEvents: 1,
			expectedError:          false,
		},
		{
			name:                      "disenroll with CiliumEndpointSlice resources",
			namespace:                 "test-ns",
			enableCiliumEndpointSlice: true,
			endpoints: []*endpoint.Endpoint{
				createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
			},
			ciliumEndpointSlices: map[string]*v2alpha1.CiliumEndpointSlice{
				"test-ns/ces-1": {
					ObjectMeta: v1.ObjectMeta{
						Name: "ces-1",
					},
					Namespace: "test-ns",
					Endpoints: []v2alpha1.CoreCiliumEndpoint{
						{Name: "pod-1"},
						{Name: "pod-2"},
					},
				},
			},
			expectedDisenrolled:    1,
			expectedEndpointEvents: 2,
			expectedError:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Save and restore the original option value
			originalEnableCES := option.Config.EnableCiliumEndpointSlice
			defer func() {
				option.Config.EnableCiliumEndpointSlice = originalEnableCES
			}()
			option.Config.EnableCiliumEndpointSlice = tt.enableCiliumEndpointSlice
			db, _, mockEpMgr, mockEnroller, ops, endpointEventCh := setupTest(t)

			mockEpMgr.Endpoints = tt.endpoints
			mockEnroller.disenrollErr = tt.disenrollErr

			// Setup CiliumEndpoint or CiliumEndpointSlice resources
			if tt.ciliumEndpoints != nil {
				mockCEPStore := ops.ciliumEndpointResource.(*MockCiliumEndpointResource).store
				mockCEPStore.endpoints = tt.ciliumEndpoints
			}
			if tt.ciliumEndpointSlices != nil {
				mockCESStore := ops.ciliumEndpointSliceResource.(*MockCiliumEndpointSliceResource).store
				mockCESStore.slices = tt.ciliumEndpointSlices
			}

			ns := &table.EnrolledNamespace{
				Name:   tt.namespace,
				Status: reconciler.StatusPending(),
			}

			err := ops.Delete(context.Background(), db.ReadTxn(), 1, ns)

			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Len(t, mockEnroller.disenrolledIDs, tt.expectedDisenrolled)
			}

			drainEndpointEvents(t, endpointEventCh, tt.expectedEndpointEvents, xds.REMOVED)
		})
	}
}

// TestEnrollmentReconciler_EndpointCreated tests the EndpointCreated event handler,
// which enrolls newly created endpoints if their namespace is enrolled.
func TestEnrollmentReconciler_EndpointCreated(t *testing.T) {
	tests := []struct {
		name             string
		endpoint         *endpoint.Endpoint
		enrolledNs       []string
		enrollErr        error
		expectedEnrolled bool
	}{
		{
			name:             "enroll endpoint in enrolled namespace",
			endpoint:         createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
			enrolledNs:       []string{"test-ns"},
			expectedEnrolled: true,
		},
		{
			name:             "skip endpoint in unenrolled namespace",
			endpoint:         createTestEndpoint(1, "other-ns", "pod-1", "/var/run/netns/test1"),
			enrolledNs:       []string{"test-ns"},
			expectedEnrolled: false,
		},
		{
			name:             "skip endpoint without netns path",
			endpoint:         createTestEndpoint(1, "test-ns", "pod-1", ""),
			enrolledNs:       []string{"test-ns"},
			expectedEnrolled: false,
		},
		{
			name: "skip ztunnel endpoint",
			endpoint: createTestEndpointWithLabels(1, "test-ns", "ztunnel-cilium-abc", "/var/run/netns/test1", labels.Labels{
				"k8s:app": labels.NewLabel("app", "ztunnel-cilium", labels.LabelSourceK8s),
			}),
			enrolledNs:       []string{"test-ns"},
			expectedEnrolled: false,
		},
		{
			name:             "skip endpoint without namespace",
			endpoint:         createTestEndpoint(1, "", "pod-1", "/var/run/netns/test1"),
			enrolledNs:       []string{"test-ns"},
			expectedEnrolled: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, tbl, _, mockEnroller, ops, _ := setupTest(t)

			mockEnroller.enrollErr = tt.enrollErr

			// Initialize table and add enrolled namespaces.
			txn := db.WriteTxn(tbl)
			complete := tbl.RegisterInitializer(txn, "test")
			for _, ns := range tt.enrolledNs {
				tbl.Insert(txn, &table.EnrolledNamespace{
					Name:   ns,
					Status: reconciler.StatusPending(),
				})
			}
			complete(txn)
			txn.Commit()

			// Clear any enrollments from initialization.
			mockEnroller.enrolledEndpoints = make(map[uint16]*endpoint.Endpoint)

			// Trigger endpoint created event.
			ops.EndpointCreated(tt.endpoint)

			// EndpointCreated is synchronous, but we add a small delay for safety.
			time.Sleep(50 * time.Millisecond)

			if tt.expectedEnrolled {
				assert.Contains(t, mockEnroller.enrolledEndpoints, tt.endpoint.ID)
			} else {
				assert.NotContains(t, mockEnroller.enrolledEndpoints, tt.endpoint.ID)
			}
		})
	}
}

// TestEnrollmentReconciler_EndpointDeleted tests the EndpointDeleted event handler,
// which disenrolls deleted endpoints if their namespace is enrolled.
func TestEnrollmentReconciler_EndpointDeleted(t *testing.T) {
	tests := []struct {
		name                string
		endpoint            *endpoint.Endpoint
		enrolledNs          []string
		expectedDisenrolled bool
	}{
		{
			name:                "disenroll endpoint in enrolled namespace",
			endpoint:            createTestEndpoint(1, "test-ns", "pod-1", "/var/run/netns/test1"),
			enrolledNs:          []string{"test-ns"},
			expectedDisenrolled: true,
		},
		{
			name:                "skip endpoint in unenrolled namespace",
			endpoint:            createTestEndpoint(1, "other-ns", "pod-1", "/var/run/netns/test1"),
			enrolledNs:          []string{"test-ns"},
			expectedDisenrolled: false,
		},
		{
			name:                "skip endpoint without netns path",
			endpoint:            createTestEndpoint(1, "test-ns", "pod-1", ""),
			enrolledNs:          []string{"test-ns"},
			expectedDisenrolled: false,
		},
		{
			name: "skip ztunnel endpoint",
			endpoint: createTestEndpointWithLabels(1, "test-ns", "ztunnel-cilium-xyz", "/var/run/netns/test1", labels.Labels{
				"k8s:app": labels.NewLabel("app", "ztunnel-cilium", labels.LabelSourceK8s),
			}),
			enrolledNs:          []string{"test-ns"},
			expectedDisenrolled: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, tbl, _, mockEnroller, ops, _ := setupTest(t)

			// Initialize table and add enrolled namespaces.
			txn := db.WriteTxn(tbl)
			complete := tbl.RegisterInitializer(txn, "test")
			for _, ns := range tt.enrolledNs {
				tbl.Insert(txn, &table.EnrolledNamespace{
					Name:   ns,
					Status: reconciler.StatusPending(),
				})
			}
			complete(txn)
			txn.Commit()

			// Clear disenrollment tracking.
			mockEnroller.disenrolledIDs = []uint16{}

			// Trigger endpoint deleted event.
			ops.EndpointDeleted(tt.endpoint, endpoint.DeleteConfig{})

			// EndpointDeleted is synchronous, but we add a small delay for safety.
			time.Sleep(50 * time.Millisecond)

			if tt.expectedDisenrolled {
				assert.Contains(t, mockEnroller.disenrolledIDs, tt.endpoint.ID)
			} else {
				assert.NotContains(t, mockEnroller.disenrolledIDs, tt.endpoint.ID)
			}
		})
	}
}

func TestIsZtunnelPod(t *testing.T) {
	previous := option.Config.K8sNamespace
	option.Config.K8sNamespace = "kube-system"
	t.Cleanup(func() { option.Config.K8sNamespace = previous })
	ops := &EnrollmentReconciler{}
	epPodLabelsOnly := createTestEndpoint(2, "kube-system", "ztunnel-cilium-def", "/var/run/netns/ztunnel2")
	pod := &slim_corev1.Pod{
		ObjectMeta: slim_metav1.ObjectMeta{
			Namespace: "kube-system",
			Labels:    map[string]string{"app": "ztunnel-cilium"},
		},
	}
	epPodLabelsOnly.SetPod(pod)
	assert.False(t, ops.isZtunnelPod(epPodLabelsOnly))
	controller := true
	pod.OwnerReferences = []slim_metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "ztunnel-cilium", Controller: &controller}}
	epPodLabelsOnly.SetPod(pod)
	assert.True(t, ops.isZtunnelPod(epPodLabelsOnly))
	pod.Namespace = "workloads"
	epPodLabelsOnly.SetPod(pod)
	assert.False(t, ops.isZtunnelPod(epPodLabelsOnly))

	epLegacyKey := createTestEndpointWithLabels(
		3, "kube-system", "ztunnel-cilium-ghi", "/var/run/netns/ztunnel3",
		labels.Labels{"k8s:app": labels.NewLabel("app", "ztunnel-cilium", labels.LabelSourceK8s)},
	)
	assert.True(t, ops.isZtunnelPod(epLegacyKey))

	epRegularPod := createTestEndpointWithLabels(
		4, "kube-system", "app-pod", "/var/run/netns/app",
		labels.Map2Labels(map[string]string{"app": "nginx"}, labels.LabelSourceK8s),
	)
	assert.False(t, ops.isZtunnelPod(epRegularPod))
}

// blockingRestorer exposes restored endpoints immediately but never finishes
// regenerating them.
type blockingRestorer struct{}

func (blockingRestorer) WaitForEndpointRestoreWithoutRegeneration(ctx context.Context) error {
	return nil
}

func (blockingRestorer) WaitForEndpointRestore(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (blockingRestorer) WaitForInitialPolicy(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestEnrollmentReconciler_StartSeedsBeforeRegeneration verifies that the
// initial snapshot does not wait for restored endpoints to be regenerated when
// their pods can be resolved from the pod table, and that restored endpoints
// without pod metadata are classified from that table.
func TestEnrollmentReconciler_StartSeedsBeforeRegeneration(t *testing.T) {
	previous := option.Config.K8sNamespace
	option.Config.K8sNamespace = "kube-system"
	t.Cleanup(func() { option.Config.K8sNamespace = previous })

	setup := func(t *testing.T, withPods bool) (*EnrollmentReconciler, *MockEndpointEnroller, func()) {
		db := statedb.New()
		nsTable, err := table.NewEnrolledNamespacesTable(db)
		require.NoError(t, err)
		podTable, err := k8sTables.NewPodTable(db)
		require.NoError(t, err)

		controller := true
		wtxn := db.WriteTxn(nsTable, podTable)
		for _, ns := range []string{"test-ns", "kube-system"} {
			_, _, err := nsTable.Insert(wtxn, &table.EnrolledNamespace{Name: ns, Status: reconciler.StatusPending()})
			require.NoError(t, err)
		}
		completePods := podTable.RegisterInitializer(wtxn, "test")
		for _, pod := range []*slim_corev1.Pod{
			{ObjectMeta: slim_metav1.ObjectMeta{Namespace: "test-ns", Name: "app", UID: "uid-app"}},
			{ObjectMeta: slim_metav1.ObjectMeta{
				Namespace: "kube-system", Name: "ztunnel-cilium-abc", UID: "uid-zt",
				Labels: map[string]string{"app": "ztunnel-cilium"},
				OwnerReferences: []slim_metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "DaemonSet", Name: "ztunnel-cilium", Controller: &controller,
				}},
			}},
		} {
			_, _, err := podTable.Insert(wtxn, k8sTables.LocalPod{Pod: pod})
			require.NoError(t, err)
		}
		wtxn.Commit()

		restoredEndpoint := func(id uint16, namespace, name, uid string) *endpoint.Endpoint {
			ep := createTestEndpoint(id, namespace, name, "/var/run/netns/"+name)
			ep.K8sUID = uid
			return ep
		}
		epMgr := testendpointmanager.NewMockEndpointManager()
		epMgr.Endpoints = []*endpoint.Endpoint{
			restoredEndpoint(1, "test-ns", "app", "uid-app"),
			restoredEndpoint(2, "kube-system", "ztunnel-cilium-abc", "uid-zt"),
		}

		restorer, restorerPromise := promise.New[endpointstate.Restorer]()
		restorer.Resolve(blockingRestorer{})
		enroller := NewMockEndpointEnroller()
		ops := &EnrollmentReconciler{
			db:                     db,
			logger:                 hivetest.Logger(t),
			enrolledNamespaceTable: nsTable,
			endpointManager:        epMgr,
			endpointEnroller:       enroller,
			restorerPromise:        restorerPromise,
			seeded:                 make(chan struct{}),
		}
		if withPods {
			ops.pods = podTable
		}
		initPods := func() {
			wtxn := db.WriteTxn(podTable)
			completePods(wtxn)
			wtxn.Commit()
		}
		return ops, enroller, initPods
	}

	t.Run("pod table available", func(t *testing.T) {
		ops, enroller, initPods := setup(t, true)
		done := make(chan error, 1)
		go func() { done <- ops.Start(context.Background()) }()

		select {
		case err := <-done:
			t.Fatalf("Start returned before the pod table was initialized: %v", err)
		case <-time.After(100 * time.Millisecond):
		}

		initPods()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Start is waiting for restored endpoints to be regenerated")
		}
		require.Len(t, enroller.enrolledEndpoints, 1, "the restored ztunnel endpoint must be excluded")
		require.Contains(t, enroller.enrolledEndpoints, uint16(1))
	})

	t.Run("pod table unavailable", func(t *testing.T) {
		ops, enroller, initPods := setup(t, false)
		initPods()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, ops.Start(ctx), context.DeadlineExceeded)
		require.Empty(t, enroller.enrolledEndpoints)
	})
}

// testFence records the wait functions added to it.
type testFence map[string]func(context.Context) error

func (f testFence) Add(name string, waitFn func(context.Context) error) {
	f[name] = waitFn
}

func (f testFence) Wait(ctx context.Context) error {
	for _, waitFn := range f {
		if err := waitFn(ctx); err != nil {
			return err
		}
	}
	return nil
}

// TestEnrollmentReconciler_EndpointAPIWaitsForInitialSnapshot verifies that
// endpoint creation waits until the initial snapshot is seeded, as the
// reconciler does not redirect endpoints created earlier to ztunnel before a
// ztunnel receives the snapshot. Without the pod table, it must not wait: the
// snapshot then waits for restored endpoints to be regenerated, which waits
// for the endpoint API.
func TestEnrollmentReconciler_EndpointAPIWaitsForInitialSnapshot(t *testing.T) {
	newReconciler := func(t *testing.T, withPods bool) (*EnrollmentReconciler, testFence) {
		db := statedb.New()
		nsTable, err := table.NewEnrolledNamespacesTable(db)
		require.NoError(t, err)
		var pods statedb.Table[k8sTables.LocalPod]
		if withPods {
			pods, err = k8sTables.NewPodTable(db)
			require.NoError(t, err)
		}
		restorer, restorerPromise := promise.New[endpointstate.Restorer]()
		restorer.Resolve(&MockRestorer{})
		fence := testFence{}
		ops := NewEnrollmentReconciler(params{
			Config:                 config.Config{EnableZTunnel: true},
			DB:                     db,
			EnrolledNamespaceTable: nsTable,
			Logger:                 hivetest.Logger(t),
			Lifecycle:              &cell.DefaultLifecycle{},
			EndpointManager:        testendpointmanager.NewMockEndpointManager(),
			EndpointEnroller:       NewMockEndpointEnroller(),
			RestorerPromise:        restorerPromise,
			Pods:                   pods,
			EndpointAPIFence:       fence,
		})
		return ops.(*EnrollmentReconciler), fence
	}

	t.Run("pod table available", func(t *testing.T) {
		ops, fence := newReconciler(t, true)
		require.Contains(t, fence, "ztunnel-enrollment")

		waited := make(chan error, 1)
		go func() { waited <- fence.Wait(context.Background()) }()
		select {
		case err := <-waited:
			t.Fatalf("endpoint creation did not wait for the initial snapshot: %v", err)
		case <-time.After(100 * time.Millisecond):
		}

		require.NoError(t, ops.Start(context.Background()))
		select {
		case err := <-waited:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("endpoint creation still waits after the initial snapshot was seeded")
		}
	})

	t.Run("pod table unavailable", func(t *testing.T) {
		_, fence := newReconciler(t, false)
		require.Empty(t, fence)
	})
}
