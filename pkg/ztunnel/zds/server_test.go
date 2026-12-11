// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package zds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cilium/hive/hivetest"
	"github.com/cilium/statedb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	apimachineryTypes "k8s.io/apimachinery/pkg/types"

	fakeiptables "github.com/cilium/cilium/pkg/datapath/iptables/fake"
	"github.com/cilium/cilium/pkg/endpoint"
	slim_corev1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/api/core/v1"
	slim_metav1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/apis/meta/v1"
	k8sTables "github.com/cilium/cilium/pkg/k8s/tables"
	"github.com/cilium/cilium/pkg/netns"
	"github.com/cilium/cilium/pkg/option"
	"github.com/cilium/cilium/pkg/testutils"
	"github.com/cilium/cilium/pkg/ztunnel/config"
	"github.com/cilium/cilium/pkg/ztunnel/pb"
)

var (
	zdsTestUnixAddress = "@zds-test-socket"

	testUID = "test-uid"
)

func setupZDSTestSuite(t *testing.T) *Server {
	testutils.PrivilegedTest(t)
	logger := hivetest.Logger(t)

	server := newZDSServer(serverParams{
		Config:      config.Config{EnableZTunnel: true},
		ZDSUnixAddr: zdsTestUnixAddress,
		Lifecycle:   hivetest.Lifecycle(t),
		Logger:      logger,
		IPTables:    &fakeiptables.Runner{},
	})
	require.NotNil(t, server.Server)
	require.NotNil(t, server.Server.l, "server listener should be initialized")

	return server.Server
}

func dialZDSClient(t *testing.T) (net.Conn, *ztunnelConn) {
	t.Helper()

	conn, err := net.Dial("unixpacket", zdsTestUnixAddress)
	require.NoError(t, err)

	uc, ok := conn.(*net.UnixConn)
	require.True(t, ok)

	return conn, &ztunnelConn{conn: uc}
}

func sendHello(t *testing.T, conn net.Conn) {
	t.Helper()

	helloMsg := &pb.ZdsHello{Version: pb.Version_V1}
	data, err := proto.Marshal(helloMsg)
	require.NoError(t, err)
	_, err = conn.Write(data)
	require.NoError(t, err)
}

func expectSnapshotAndAck(t *testing.T, clientZC *ztunnelConn, conn net.Conn, ackErr string) {
	t.Helper()

	req := &pb.WorkloadRequest{}
	err := clientZC.readMsg(req)
	require.NoError(t, err)
	require.NotNil(t, req.GetSnapshotSent(), "Expected SnapshotSent, got %T", req.Payload)

	ack := &pb.WorkloadResponse{
		Payload: &pb.WorkloadResponse_Ack{
			Ack: &pb.Ack{Error: ackErr},
		},
	}
	ackData, err := proto.Marshal(ack)
	require.NoError(t, err)
	_, err = conn.Write(ackData)
	require.NoError(t, err)
}

func TestPrivilegedZDSConnHandler(t *testing.T) {
	server := setupZDSTestSuite(t)

	server.SeedInitialSnapshot()

	conn, clientZC := dialZDSClient(t)
	defer conn.Close()

	sendHello(t, conn)

	expectSnapshotAndAck(t, clientZC, conn, "")
}

func TestPrivilegedZDSConnHandlerAckError(t *testing.T) {
	server := setupZDSTestSuite(t)

	server.SeedInitialSnapshot()

	conn, clientZC := dialZDSClient(t)
	defer conn.Close()

	sendHello(t, conn)

	// Expect an error in the snapshot ack
	expectSnapshotAndAck(t, clientZC, conn, "client-side error")
}

// createTestEndpoint creates a test endpoint with a real network namespace.
// The namespace will be pinned to a temporary path so it can be used by EnrollEndpoint.
// The caller is responsible for cleaning up the namespace and unpinning it.
func createTestEndpoint(t *testing.T, uid string, id uint16) (*endpoint.Endpoint, func()) {
	t.Helper()

	ns, err := netns.New()
	require.NoError(t, err)

	// Pin the namespace to a temporary path so EnrollEndpoint can open it
	tmpDir := t.TempDir()
	netnsPath := filepath.Join(tmpDir, uid)
	f, err := os.Create(netnsPath)
	require.NoError(t, err)
	f.Close()

	// Bind mount the namespace to pin it
	// This keeps the namespace alive even after ns.Close() is called
	nsFdPath := fmt.Sprintf("/proc/self/fd/%d", ns.FD())
	err = unix.Mount(nsFdPath, netnsPath, "none", unix.MS_BIND, "")
	require.NoError(t, err)

	ns.Close()

	// Create a mock endpoint with Pod information
	ep := &endpoint.Endpoint{
		ID:           id,
		K8sUID:       uid,
		K8sPodName:   "test-pod-" + uid,
		K8sNamespace: "test-namespace",
	}
	pod := &slim_corev1.Pod{
		ObjectMeta: slim_metav1.ObjectMeta{
			Name:      ep.K8sPodName,
			Namespace: ep.K8sNamespace,
			UID:       apimachineryTypes.UID(uid),
		},
		Spec: slim_corev1.PodSpec{
			NodeName:           "test-node",
			ServiceAccountName: "test-service-account",
		},
	}
	ep.SetPod(pod)
	ep.SetContainerNetnsPath(netnsPath)

	cleanup := func() {
		unix.Unmount(netnsPath, unix.MNT_DETACH)
		os.Remove(netnsPath)
	}

	return ep, cleanup
}

func TestPrivilegedZDSConnHandlerEndpointUpdate(t *testing.T) {
	server := setupZDSTestSuite(t)

	// Seed the initial snapshot
	server.SeedInitialSnapshot()

	conn, clientZC := dialZDSClient(t)
	defer conn.Close()

	sendHello(t, conn)

	expectSnapshotAndAck(t, clientZC, conn, "")

	ep, cleanup := createTestEndpoint(t, testUID, 1)
	defer cleanup()

	// Enroll the endpoint in a goroutine to avoid deadlock
	enrollDone := make(chan error, 1)
	go func() {
		enrollDone <- server.EnrollEndpoint(ep)
	}()

	// Read and ACK the enrollment message
	req := &pb.WorkloadRequest{}
	err := clientZC.readMsg(req)
	require.NoError(t, err)
	require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
	require.Equal(t, testUID, req.GetAdd().GetUid(), "Expected Add UID %s, got %s", testUID, req.GetAdd().GetUid())

	ack := &pb.WorkloadResponse{
		Payload: &pb.WorkloadResponse_Ack{
			Ack: &pb.Ack{},
		},
	}
	ackData, err := proto.Marshal(ack)
	require.NoError(t, err)
	_, err = conn.Write(ackData)
	require.NoError(t, err)

	// Wait for enrollment to complete
	err = <-enrollDone
	require.NoError(t, err)

	// Disenroll the endpoint in a goroutine
	go func() {
		enrollDone <- server.DisenrollEndpoint(ep)
	}()

	// Read and ACK the disenrollment message
	req = &pb.WorkloadRequest{}
	err = clientZC.readMsg(req)
	require.NoError(t, err)
	require.NotNil(t, req.GetDel(), "Expected Del, got %T", req.Payload)
	require.Equal(t, testUID, req.GetDel().GetUid(), "Expected Del UID %s, got %s", testUID, req.GetDel().GetUid())

	ackData, err = proto.Marshal(ack)
	require.NoError(t, err)
	_, err = conn.Write(ackData)
	require.NoError(t, err)

	// Wait for disenrollment to complete
	err = <-enrollDone
	require.NoError(t, err)

	// The endpoint should be evicted from the cache after a successful disenroll.
	server.endpointCacheMutex.Lock()
	_, ok := server.endpointCache[ep.GetID16()]
	server.endpointCacheMutex.Unlock()
	require.False(t, ok, "endpoint should be evicted from cache after disenroll")
}

// TestPrivilegedZDSRollingUpdate tests the scenario where a ztunnel pod is rolling updated.
// This simulates graceful same-node overlap:
// 1. Old ztunnel connects and receives the current state
// 2. Workload updates are sent to old ztunnel via EnrollEndpoint, and cached
// 3. New ztunnel connects while old ztunnel is still serving
// 4. Both connections stay active concurrently and new ztunnel receives the full snapshot
// 5. Subsequent enrollments and disenrollments are delivered to both connections during overlap
// 6. Old ztunnel closes cleanly after draining; server cleans it up while new ztunnel keeps serving
func TestPrivilegedZDSRollingUpdate(t *testing.T) {
	server := setupZDSTestSuite(t)

	server.SeedInitialSnapshot()

	// First ztunnel connects (old version)
	oldConn, oldClientZC := dialZDSClient(t)
	defer oldConn.Close()

	sendHello(t, oldConn)
	expectSnapshotAndAck(t, oldClientZC, oldConn, "")

	ep1, cleanup1 := createTestEndpoint(t, "workload-1", 1)
	defer cleanup1()

	enrollDone := make(chan error, 1)
	go func() {
		enrollDone <- server.EnrollEndpoint(ep1)
	}()

	req := &pb.WorkloadRequest{}
	err := oldClientZC.readMsg(req)
	require.NoError(t, err)
	require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
	require.Equal(t, "workload-1", req.GetAdd().GetUid())

	ack := &pb.WorkloadResponse{
		Payload: &pb.WorkloadResponse_Ack{
			Ack: &pb.Ack{},
		},
	}
	ackData, err := proto.Marshal(ack)
	require.NoError(t, err)
	_, err = oldConn.Write(ackData)
	require.NoError(t, err)

	err = <-enrollDone
	require.NoError(t, err)

	ep2, cleanup2 := createTestEndpoint(t, "workload-2", 2)
	defer cleanup2()

	go func() {
		enrollDone <- server.EnrollEndpoint(ep2)
	}()

	err = oldClientZC.readMsg(req)
	require.NoError(t, err)
	require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
	require.Equal(t, "workload-2", req.GetAdd().GetUid())

	_, err = oldConn.Write(ackData)
	require.NoError(t, err)

	err = <-enrollDone
	require.NoError(t, err)

	// Now simulate a rolling update: new ztunnel connects while old ztunnel stays active
	newConn, newClientZC := dialZDSClient(t)
	defer newConn.Close()

	sendHello(t, newConn)

	// New ztunnel should receive the snapshot which includes BOTH workloads
	receivedUIDs := make(map[string]bool)

	err = newClientZC.readMsg(req)
	require.NoError(t, err)
	require.NotNil(t, req.GetAdd(), "Expected Add in snapshot, got %T", req.Payload)
	receivedUIDs[req.GetAdd().GetUid()] = true
	_, err = newConn.Write(ackData)
	require.NoError(t, err)

	err = newClientZC.readMsg(req)
	require.NoError(t, err)
	require.NotNil(t, req.GetAdd(), "Expected Add in snapshot, got %T", req.Payload)
	receivedUIDs[req.GetAdd().GetUid()] = true
	_, err = newConn.Write(ackData)
	require.NoError(t, err)

	require.True(t, receivedUIDs["workload-1"], "Expected to receive workload-1 in snapshot")
	require.True(t, receivedUIDs["workload-2"], "Expected to receive workload-2 in snapshot")

	// Snapshot sent marker
	err = newClientZC.readMsg(req)
	require.NoError(t, err)
	require.NotNil(t, req.GetSnapshotSent(), "Expected SnapshotSent, got %T", req.Payload)
	_, err = newConn.Write(ackData)
	require.NoError(t, err)

	require.Equal(t, 2, server.activeConnCount(), "Both old and new ztunnel should coexist during overlap")

	// Enrolling a new workload during overlap must notify BOTH connections.
	ep3, cleanup3 := createTestEndpoint(t, "workload-3", 3)
	defer cleanup3()

	go func() {
		enrollDone <- server.EnrollEndpoint(ep3)
	}()

	reqOld := &pb.WorkloadRequest{}
	err = oldClientZC.readMsg(reqOld)
	require.NoError(t, err)
	require.NotNil(t, reqOld.GetAdd(), "Expected Add on old ztunnel, got %T", reqOld.Payload)
	require.Equal(t, "workload-3", reqOld.GetAdd().GetUid())
	_, err = oldConn.Write(ackData)
	require.NoError(t, err)

	reqNew := &pb.WorkloadRequest{}
	err = newClientZC.readMsg(reqNew)
	require.NoError(t, err)
	require.NotNil(t, reqNew.GetAdd(), "Expected Add on new ztunnel, got %T", reqNew.Payload)
	require.Equal(t, "workload-3", reqNew.GetAdd().GetUid())
	_, err = newConn.Write(ackData)
	require.NoError(t, err)

	err = <-enrollDone
	require.NoError(t, err)

	// Disenrolling during overlap must notify BOTH connections.
	go func() {
		enrollDone <- server.DisenrollEndpoint(ep1)
	}()

	err = oldClientZC.readMsg(reqOld)
	require.NoError(t, err)
	require.Equal(t, "workload-1", reqOld.GetDel().GetUid())
	_, err = oldConn.Write(ackData)
	require.NoError(t, err)

	err = newClientZC.readMsg(reqNew)
	require.NoError(t, err)
	require.Equal(t, "workload-1", reqNew.GetDel().GetUid())
	_, err = newConn.Write(ackData)
	require.NoError(t, err)

	err = <-enrollDone
	require.NoError(t, err)

	// Old ztunnel finishes draining and closes its connection cleanly.
	require.NoError(t, oldConn.Close())
	require.Eventually(t, func() bool {
		return server.activeConnCount() == 1
	}, 3*time.Second, 25*time.Millisecond)

	// Subsequent enrollment continues to succeed on the replacement connection.
	ep4, cleanup4 := createTestEndpoint(t, "workload-4", 4)
	defer cleanup4()

	go func() {
		enrollDone <- server.EnrollEndpoint(ep4)
	}()

	err = newClientZC.readMsg(reqNew)
	require.NoError(t, err)
	require.Equal(t, "workload-4", reqNew.GetAdd().GetUid())
	_, err = newConn.Write(ackData)
	require.NoError(t, err)

	err = <-enrollDone
	require.NoError(t, err)
}

func setupUnprivilegedZDSTestServer(t *testing.T, keepaliveInterval time.Duration, opts ...func(*Server)) (*Server, string) {
	t.Helper()

	sockPath := filepath.Join(t.TempDir(), "ztunnel.sock")
	resolvedAddr, err := net.ResolveUnixAddr("unixpacket", sockPath)
	require.NoError(t, err)
	l, err := net.ListenUnix("unixpacket", resolvedAddr)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(sockPath, 0o600))

	metrics := NewMetrics()
	metrics.Enable()
	srv := &Server{
		l:                     l,
		logger:                hivetest.Logger(t),
		endpointCache:         make(map[uint16]enrolledEndpoint),
		conns:                 make(map[uint64]*ztunnelConn),
		initialSnapshotSeeded: make(chan struct{}),
		metrics:               metrics,
		iptables:              &fakeiptables.Runner{},
		readWriteDeadline:     2 * time.Second,
		keepaliveInterval:     keepaliveInterval,
		checkAliveTimeout:     5 * time.Millisecond,
		updateBufferSize:      defaultUpdateBufferSize,
		updateEnqueueTimeout:  2 * time.Second,
	}
	for _, opt := range opts {
		opt(srv)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	return srv, sockPath
}

func dialZDSAt(t *testing.T, addr string) (net.Conn, *ztunnelConn) {
	t.Helper()

	conn, err := net.Dial("unixpacket", addr)
	require.NoError(t, err)
	uc, ok := conn.(*net.UnixConn)
	require.True(t, ok)
	return conn, &ztunnelConn{conn: uc}
}

func newMockPodEndpoint(id uint16, uid, netnsPath string) *endpoint.Endpoint {
	ep := &endpoint.Endpoint{
		ID:           id,
		K8sUID:       uid,
		K8sPodName:   "pod-" + uid,
		K8sNamespace: "default",
	}
	ep.SetPod(&slim_corev1.Pod{
		ObjectMeta: slim_metav1.ObjectMeta{
			Name:      ep.K8sPodName,
			Namespace: ep.K8sNamespace,
			UID:       apimachineryTypes.UID(uid),
		},
		Spec: slim_corev1.PodSpec{
			NodeName:           "node-1",
			ServiceAccountName: "default",
		},
	})
	ep.SetContainerNetnsPath(netnsPath)
	return ep
}

func TestZDSOverlappingConnections(t *testing.T) {
	server, sockPath := setupUnprivilegedZDSTestServer(t, 30*time.Millisecond)

	// Verify socket permissions are restricted to owner.
	fi, err := os.Stat(sockPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	server.SeedInitialSnapshot()

	oldConn, oldZC := dialZDSAt(t, sockPath)
	defer oldConn.Close()
	sendHello(t, oldConn)
	expectSnapshotAndAck(t, oldZC, oldConn, "")

	newConn, newZC := dialZDSAt(t, sockPath)
	defer newConn.Close()
	sendHello(t, newConn)
	expectSnapshotAndAck(t, newZC, newConn, "")

	require.Equal(t, 2, server.activeConnCount())

	// Disenrolling an endpoint whose netns already vanished skips iptables
	// and fans out DelWorkload to both overlapping connections.
	vanished := newMockPodEndpoint(42, "uid-vanished", filepath.Join(t.TempDir(), "missing-netns"))
	server.endpointCacheMutex.Lock()
	server.endpointCache[vanished.GetID16()] = enrolledEndpoint{
		ep:       vanished,
		workload: &pb.AddWorkload{Uid: "uid-vanished"},
	}
	server.endpointCacheMutex.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- server.DisenrollEndpoint(vanished)
	}()

	ackData, err := proto.Marshal(&pb.WorkloadResponse{
		Payload: &pb.WorkloadResponse_Ack{Ack: &pb.Ack{}},
	})
	require.NoError(t, err)

	reqOld := &pb.WorkloadRequest{}
	require.NoError(t, oldZC.readMsg(reqOld))
	require.Equal(t, "uid-vanished", reqOld.GetDel().GetUid())
	_, err = oldConn.Write(ackData)
	require.NoError(t, err)

	reqNew := &pb.WorkloadRequest{}
	require.NoError(t, newZC.readMsg(reqNew))
	require.Equal(t, "uid-vanished", reqNew.GetDel().GetUid())
	_, err = newConn.Write(ackData)
	require.NoError(t, err)

	require.NoError(t, <-done)

	// Closing the old connection is detected via keepalive without needing another event.
	require.NoError(t, oldConn.Close())
	require.Eventually(t, func() bool {
		return server.activeConnCount() == 1
	}, 2*time.Second, 15*time.Millisecond)
}

func TestZDSOverlapSurvivesOutgoingDisconnect(t *testing.T) {
	server, sockPath := setupUnprivilegedZDSTestServer(t, 5*time.Second) // keep oldConn registered until broadcast hits it

	server.SeedInitialSnapshot()

	oldConn, oldZC := dialZDSAt(t, sockPath)
	sendHello(t, oldConn)
	expectSnapshotAndAck(t, oldZC, oldConn, "")

	newConn, newZC := dialZDSAt(t, sockPath)
	defer newConn.Close()
	sendHello(t, newConn)
	expectSnapshotAndAck(t, newZC, newConn, "")

	// Close the outgoing peer immediately before broadcasting a disenrollment.
	require.NoError(t, oldConn.Close())

	ep := newMockPodEndpoint(99, "uid-closing", filepath.Join(t.TempDir(), "missing-netns"))
	done := make(chan error, 1)
	go func() {
		done <- server.DisenrollEndpoint(ep)
	}()

	ackData, err := proto.Marshal(&pb.WorkloadResponse{
		Payload: &pb.WorkloadResponse_Ack{Ack: &pb.Ack{}},
	})
	require.NoError(t, err)

	reqNew := &pb.WorkloadRequest{}
	require.NoError(t, newZC.readMsg(reqNew))
	require.Equal(t, "uid-closing", reqNew.GetDel().GetUid())
	_, err = newConn.Write(ackData)
	require.NoError(t, err)

	// Must succeed because the replacement connection ACKed cleanly.
	require.NoError(t, <-done)

	require.Eventually(t, func() bool {
		return server.activeConnCount() == 1
	}, 2*time.Second, 15*time.Millisecond)
}

func TestZDSInitialSnapshotSkipsVanishedNetns(t *testing.T) {
	server, sockPath := setupUnprivilegedZDSTestServer(t, 30*time.Millisecond)

	vanished := newMockPodEndpoint(7, "uid-stale", filepath.Join(t.TempDir(), "gone-netns"))
	server.SeedInitialSnapshot(vanished)

	conn, clientZC := dialZDSAt(t, sockPath)
	defer conn.Close()
	sendHello(t, conn)

	// Replacement ztunnel still receives SnapshotSent instead of failing readiness.
	expectSnapshotAndAck(t, clientZC, conn, "")
}

// TestPrivilegedZDSDisenrollMissingNetns verifies that when an endpoint's netns
// is already gone (e.g. CNI DEL ran before disenrollment), disenroll still drops
// the workload from ztunnel and evicts the stale cache entry instead of leaking
// it, which would otherwise abort a later sendInitialSnapshot.
func TestPrivilegedZDSDisenrollMissingNetns(t *testing.T) {
	server := setupZDSTestSuite(t)
	server.SeedInitialSnapshot()

	conn, clientZC := dialZDSClient(t)
	defer conn.Close()

	sendHello(t, conn)
	expectSnapshotAndAck(t, clientZC, conn, "")

	ep, cleanup := createTestEndpoint(t, testUID, 1)
	defer cleanup()

	ack := &pb.WorkloadResponse{Payload: &pb.WorkloadResponse_Ack{Ack: &pb.Ack{}}}
	ackData, err := proto.Marshal(ack)
	require.NoError(t, err)

	// Enroll so the endpoint is in the cache.
	enrollDone := make(chan error, 1)
	go func() { enrollDone <- server.EnrollEndpoint(ep) }()

	req := &pb.WorkloadRequest{}
	require.NoError(t, clientZC.readMsg(req))
	require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
	_, err = conn.Write(ackData)
	require.NoError(t, err)
	require.NoError(t, <-enrollDone)

	// Simulate CNI DEL removing the netns before disenroll: point the endpoint at
	// a netns path that no longer exists so OpenPinned returns ENOENT.
	ep.SetContainerNetnsPath(filepath.Join(t.TempDir(), "missing-netns"))

	disenrollDone := make(chan error, 1)
	go func() { disenrollDone <- server.DisenrollEndpoint(ep) }()

	// ztunnel still receives a Del for the workload.
	req = &pb.WorkloadRequest{}
	require.NoError(t, clientZC.readMsg(req))
	require.NotNil(t, req.GetDel(), "Expected Del, got %T", req.Payload)
	require.Equal(t, testUID, req.GetDel().GetUid())
	_, err = conn.Write(ackData)
	require.NoError(t, err)
	require.NoError(t, <-disenrollDone)

	// The stale entry must be evicted.
	server.endpointCacheMutex.Lock()
	_, ok := server.endpointCache[ep.GetID16()]
	server.endpointCacheMutex.Unlock()
	require.False(t, ok, "endpoint should be evicted from cache when netns is gone")
}

// TestPrivilegedZDSDisenrollNetnsOpenError verifies that a non-ENOENT failure to
// open the netns (e.g. a live pod hitting a transient error) fails closed: the
// endpoint stays enrolled in the cache and no Del is sent to ztunnel.
func TestPrivilegedZDSDisenrollNetnsOpenError(t *testing.T) {
	server := setupZDSTestSuite(t)
	server.SeedInitialSnapshot()

	conn, clientZC := dialZDSClient(t)
	defer conn.Close()

	sendHello(t, conn)
	expectSnapshotAndAck(t, clientZC, conn, "")

	ep, cleanup := createTestEndpoint(t, testUID, 1)
	defer cleanup()

	ack := &pb.WorkloadResponse{Payload: &pb.WorkloadResponse_Ack{Ack: &pb.Ack{}}}
	ackData, err := proto.Marshal(ack)
	require.NoError(t, err)

	enrollDone := make(chan error, 1)
	go func() { enrollDone <- server.EnrollEndpoint(ep) }()

	req := &pb.WorkloadRequest{}
	require.NoError(t, clientZC.readMsg(req))
	require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
	_, err = conn.Write(ackData)
	require.NoError(t, err)
	require.NoError(t, <-enrollDone)

	// Force a non-ENOENT open error: a path whose parent is a regular file yields
	// ENOTDIR, for which os.IsNotExist is false.
	notDir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notDir, nil, 0o600))
	ep.SetContainerNetnsPath(filepath.Join(notDir, "netns"))

	// Disenroll returns the error synchronously, before any Del is sent.
	require.Error(t, server.DisenrollEndpoint(ep))

	// The next message must be the second endpoint's Add, not a Del.
	ep2, cleanup2 := createTestEndpoint(t, "second-ep", 2)
	defer cleanup2()
	go func() { enrollDone <- server.EnrollEndpoint(ep2) }()

	req = &pb.WorkloadRequest{}
	require.NoError(t, clientZC.readMsg(req))
	require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
	require.Equal(t, "second-ep", req.GetAdd().GetUid())
	_, err = conn.Write(ackData)
	require.NoError(t, err)
	require.NoError(t, <-enrollDone)

	// The endpoint must remain enrolled (fail closed).
	server.endpointCacheMutex.Lock()
	_, ok := server.endpointCache[ep.GetID16()]
	server.endpointCacheMutex.Unlock()
	require.True(t, ok, "endpoint should remain in cache on a non-ENOENT netns error")
}

// TestPrivilegedZDSSnapshotSkipsMissingNetns verifies that an endpoint whose
// netns is already gone is skipped during the initial snapshot (rather than
// aborting it), so a live endpoint and the SnapshotSent marker are still
// delivered. A stale cache entry must not break the whole snapshot.
func TestPrivilegedZDSSnapshotSkipsMissingNetns(t *testing.T) {
	server := setupZDSTestSuite(t)

	ep1, cleanup1 := createTestEndpoint(t, "live-ep", 1)
	defer cleanup1()
	ep2, cleanup2 := createTestEndpoint(t, "missing-ep", 2)
	defer cleanup2()

	server.SeedInitialSnapshot(ep1, ep2)

	// Make ep2's netns disappear so OpenPinned returns ENOENT during the snapshot.
	ep2.SetContainerNetnsPath(filepath.Join(t.TempDir(), "missing-netns"))

	conn, clientZC := dialZDSClient(t)
	defer conn.Close()
	sendHello(t, conn)

	ack := &pb.WorkloadResponse{Payload: &pb.WorkloadResponse_Ack{Ack: &pb.Ack{}}}
	ackData, err := proto.Marshal(ack)
	require.NoError(t, err)

	// The snapshot should deliver the live endpoint and the SnapshotSent marker,
	// skipping the endpoint whose netns is gone. Map iteration order is not
	// deterministic, so collect by UID until SnapshotSent arrives.
	receivedUIDs := make(map[string]bool)
	for {
		req := &pb.WorkloadRequest{}
		require.NoError(t, clientZC.readMsg(req))
		if req.GetSnapshotSent() != nil {
			_, err = conn.Write(ackData)
			require.NoError(t, err)
			break
		}
		require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
		receivedUIDs[req.GetAdd().GetUid()] = true
		_, err = conn.Write(ackData)
		require.NoError(t, err)
	}

	require.True(t, receivedUIDs["live-ep"], "live endpoint should be in the snapshot")
	require.False(t, receivedUIDs["missing-ep"], "endpoint with missing netns should be skipped")

	server.endpointCacheMutex.Lock()
	_, stale := server.endpointCache[ep2.GetID16()]
	server.endpointCacheMutex.Unlock()
	require.False(t, stale, "endpoint with missing netns should be evicted")
}

// TestPrivilegedZDSSnapshotAbortsOnNetnsError verifies that a non-ENOENT failure
// to open an endpoint's netns still aborts the initial snapshot (original
// behavior), so the connection is closed without a SnapshotSent marker.
func TestPrivilegedZDSSnapshotAbortsOnNetnsError(t *testing.T) {
	server := setupZDSTestSuite(t)

	ep, cleanup := createTestEndpoint(t, "err-ep", 1)
	defer cleanup()

	server.SeedInitialSnapshot(ep)

	// Force a non-ENOENT open error: a path whose parent is a regular file yields
	// ENOTDIR, for which os.IsNotExist is false.
	notDir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notDir, nil, 0o600))
	ep.SetContainerNetnsPath(filepath.Join(notDir, "netns"))

	conn, clientZC := dialZDSClient(t)
	defer conn.Close()
	sendHello(t, conn)

	// The snapshot aborts before SnapshotSent and the server closes the
	// connection, so the client read fails.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	req := &pb.WorkloadRequest{}
	require.ErrorIs(t, clientZC.readMsg(req), io.EOF, "snapshot should abort on a non-ENOENT netns error")
}

func marshalAck(t *testing.T, ackErr string) []byte {
	t.Helper()

	data, err := proto.Marshal(&pb.WorkloadResponse{
		Payload: &pb.WorkloadResponse_Ack{Ack: &pb.Ack{Error: ackErr}},
	})
	require.NoError(t, err)
	return data
}

func expectAddAndAck(t *testing.T, clientZC *ztunnelConn, conn net.Conn, uid, ackErr string) {
	t.Helper()

	req := &pb.WorkloadRequest{}
	require.NoError(t, clientZC.readMsg(req))
	require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
	require.Equal(t, uid, req.GetAdd().GetUid())
	_, err := conn.Write(marshalAck(t, ackErr))
	require.NoError(t, err)
}

// expectSnapshot ACKs an initial snapshot, rejecting the workloads in
// rejectUIDs, and returns the UIDs it contained once SnapshotSent arrives.
func expectSnapshot(t *testing.T, clientZC *ztunnelConn, conn net.Conn, rejectUIDs ...string) map[string]bool {
	t.Helper()

	uids := make(map[string]bool)
	for {
		req := &pb.WorkloadRequest{}
		require.NoError(t, clientZC.readMsg(req))
		if req.GetSnapshotSent() != nil {
			_, err := conn.Write(marshalAck(t, ""))
			require.NoError(t, err)
			return uids
		}
		require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
		uid := req.GetAdd().GetUid()
		uids[uid] = true
		ackErr := ""
		if slices.Contains(rejectUIDs, uid) {
			ackErr = "rejected " + uid
		}
		_, err := conn.Write(marshalAck(t, ackErr))
		require.NoError(t, err)
	}
}

// TestPrivilegedZDSStalledReplacementResynchronizes verifies that the outgoing
// ztunnel's ACK cannot mask an update the replacement ztunnel never
// acknowledged: the replacement is disconnected, and after reconnecting it
// receives every enrolled workload, so nothing is missing once the outgoing
// ztunnel leaves.
func TestPrivilegedZDSStalledReplacementResynchronizes(t *testing.T) {
	testutils.PrivilegedTest(t)

	for _, tc := range []struct {
		name string
		opt  func(*Server)
	}{
		{
			// Unbuffered updates keep the replacement busy waiting for the
			// first ACK, so the next update cannot be enqueued for it.
			name: "enqueue timeout",
			opt: func(s *Server) {
				s.updateBufferSize = 0
				s.updateEnqueueTimeout = time.Second
				s.readWriteDeadline = time.Minute
			},
		},
		{
			name: "ack timeout",
			opt: func(s *Server) {
				s.readWriteDeadline = time.Second
				s.updateEnqueueTimeout = time.Minute
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, sockPath := setupUnprivilegedZDSTestServer(t, 50*time.Millisecond, tc.opt)
			server.SeedInitialSnapshot()

			oldConn, oldZC := dialZDSAt(t, sockPath)
			defer oldConn.Close()
			require.NoError(t, oldConn.SetDeadline(time.Now().Add(30*time.Second)))
			sendHello(t, oldConn)
			require.Empty(t, expectSnapshot(t, oldZC, oldConn))

			newConn, newZC := dialZDSAt(t, sockPath)
			defer newConn.Close()
			require.NoError(t, newConn.SetDeadline(time.Now().Add(30*time.Second)))
			sendHello(t, newConn)
			require.Empty(t, expectSnapshot(t, newZC, newConn))

			epA, cleanupA := createTestEndpoint(t, "workload-a", 1)
			defer cleanupA()
			epB, cleanupB := createTestEndpoint(t, "workload-b", 2)
			defer cleanupB()

			enrollA := make(chan error, 1)
			go func() { enrollA <- server.EnrollEndpoint(epA) }()

			// The outgoing ztunnel ACKs A. The replacement receives A and
			// never ACKs it.
			expectAddAndAck(t, oldZC, oldConn, "workload-a", "")
			req := &pb.WorkloadRequest{}
			require.NoError(t, newZC.readMsg(req))
			require.Equal(t, "workload-a", req.GetAdd().GetUid())

			enrollB := make(chan error, 1)
			go func() { enrollB <- server.EnrollEndpoint(epB) }()
			expectAddAndAck(t, oldZC, oldConn, "workload-b", "")

			// The outgoing ACK lets B succeed even though the replacement
			// missed it, so the replacement must have been disconnected.
			require.NoError(t, <-enrollB)
			require.NoError(t, newConn.SetReadDeadline(time.Now().Add(5*time.Second)))
			require.ErrorIs(t, newZC.readMsg(req), io.EOF,
				"replacement that missed an update must be disconnected")
			require.NoError(t, <-enrollA)

			// The outgoing ztunnel drains and leaves.
			require.NoError(t, oldConn.Close())
			require.Eventually(t, func() bool {
				return server.activeConnCount() == 0
			}, 5*time.Second, 25*time.Millisecond)

			// The reconnecting replacement resynchronizes from the snapshot.
			reConn, reZC := dialZDSAt(t, sockPath)
			defer reConn.Close()
			require.NoError(t, reConn.SetDeadline(time.Now().Add(30*time.Second)))
			sendHello(t, reConn)
			require.Equal(t, map[string]bool{"workload-a": true, "workload-b": true},
				expectSnapshot(t, reZC, reConn))

			epC, cleanupC := createTestEndpoint(t, "workload-c", 3)
			defer cleanupC()
			enrollC := make(chan error, 1)
			go func() { enrollC <- server.EnrollEndpoint(epC) }()
			expectAddAndAck(t, reZC, reConn, "workload-c", "")
			require.NoError(t, <-enrollC)
		})
	}
}

// TestPrivilegedZDSRejectedEnrollmentResyncsOnReconnect verifies that an
// endpoint ztunnel rejected stays enrolled, so the reconnecting ztunnel
// receives it again, and that a rejected workload does not withhold the rest
// of the snapshot.
func TestPrivilegedZDSRejectedEnrollmentResyncsOnReconnect(t *testing.T) {
	testutils.PrivilegedTest(t)

	server, sockPath := setupUnprivilegedZDSTestServer(t, 50*time.Millisecond)

	ep1, cleanup1 := createTestEndpoint(t, "workload-1", 1)
	defer cleanup1()
	server.SeedInitialSnapshot(ep1)

	conn, clientZC := dialZDSAt(t, sockPath)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	sendHello(t, conn)
	require.Equal(t, map[string]bool{"workload-1": true}, expectSnapshot(t, clientZC, conn))

	ep2, cleanup2 := createTestEndpoint(t, "workload-2", 2)
	defer cleanup2()
	enrollDone := make(chan error, 1)
	go func() { enrollDone <- server.EnrollEndpoint(ep2) }()
	expectAddAndAck(t, clientZC, conn, "workload-2", "rejected")
	require.Error(t, <-enrollDone)

	// The server closes the connection that rejected the update.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	require.ErrorIs(t, clientZC.readMsg(&pb.WorkloadRequest{}), io.EOF)

	reConn, reZC := dialZDSAt(t, sockPath)
	defer reConn.Close()
	require.NoError(t, reConn.SetDeadline(time.Now().Add(30*time.Second)))
	sendHello(t, reConn)
	require.Equal(t, map[string]bool{"workload-1": true, "workload-2": true},
		expectSnapshot(t, reZC, reConn, "workload-2"))

	// The connection stays usable after the rejected snapshot entry.
	ep3, cleanup3 := createTestEndpoint(t, "workload-3", 3)
	defer cleanup3()
	go func() { enrollDone <- server.EnrollEndpoint(ep3) }()
	expectAddAndAck(t, reZC, reConn, "workload-3", "")
	require.NoError(t, <-enrollDone)
}

// setupEnrollDeliveryTestServer returns a server whose enrollments wait up to
// timeout for a ztunnel to receive them, with a local pod table to which
// ztunnel pods can be added.
func setupEnrollDeliveryTestServer(t *testing.T, timeout time.Duration) (*Server, string, func(name, podIP string, mutate ...func(*slim_corev1.Pod))) {
	t.Helper()
	testutils.PrivilegedTest(t)

	previous := option.Config.K8sNamespace
	option.Config.K8sNamespace = "kube-system"
	t.Cleanup(func() { option.Config.K8sNamespace = previous })

	db := statedb.New()
	pods, err := k8sTables.NewPodTable(db)
	require.NoError(t, err)
	server, sockPath := setupUnprivilegedZDSTestServer(t, 50*time.Millisecond, func(s *Server) {
		s.db = db
		s.pods = pods
		s.enrollDeliveryTimeout = timeout
	})
	server.SeedInitialSnapshot()

	upsertZtunnelPod := func(name, podIP string, mutate ...func(*slim_corev1.Pod)) {
		controller := true
		pod := &slim_corev1.Pod{
			ObjectMeta: slim_metav1.ObjectMeta{
				Namespace: "kube-system", Name: name, UID: apimachineryTypes.UID("uid-" + name),
				Labels: map[string]string{"app": "ztunnel-cilium"},
				OwnerReferences: []slim_metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "DaemonSet", Name: "ztunnel-cilium", Controller: &controller,
				}},
			},
			Status: slim_corev1.PodStatus{Phase: slim_corev1.PodRunning, PodIP: podIP},
		}
		for _, m := range mutate {
			m(pod)
		}
		wtxn := db.WriteTxn(pods)
		_, _, err := pods.Insert(wtxn, k8sTables.LocalPod{Pod: pod})
		require.NoError(t, err)
		wtxn.Commit()
	}
	return server, sockPath, upsertZtunnelPod
}

func enrollAsync(server *Server, ep *endpoint.Endpoint) <-chan error {
	done := make(chan error, 1)
	go func() { done <- server.EnrollEndpoint(ep) }()
	return done
}

func requireEnrollPending(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("enrollment returned before a ztunnel received it: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
}

func requireEnrollReturns(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("enrollment did not return")
		return nil
	}
}

// TestPrivilegedZDSEnrollmentWaitsForZtunnel verifies that while no ztunnel is
// connected, for example while ztunnel reconnects after an agent restart, a
// new pod's enrollment returns only once the reconnecting ztunnel acknowledged
// the workload, so the pod does not start before ztunnel serves it. Without a
// ztunnel pod that can connect it does not wait, as a pending ztunnel pod
// needs its own endpoint created first.
func TestPrivilegedZDSEnrollmentWaitsForZtunnel(t *testing.T) {
	server, sockPath, upsertZtunnelPod := setupEnrollDeliveryTestServer(t, time.Minute)

	upsertZtunnelPod("ztunnel-cilium-new", "", func(p *slim_corev1.Pod) {
		p.Status.Phase = slim_corev1.PodPending
	})
	upsertZtunnelPod("ztunnel-cilium-old", "10.0.0.1", func(p *slim_corev1.Pod) {
		p.DeletionTimestamp = &slim_metav1.Time{}
	})
	ep1, cleanup1 := createTestEndpoint(t, "workload-1", 1)
	defer cleanup1()
	require.NoError(t, requireEnrollReturns(t, enrollAsync(server, ep1)))

	upsertZtunnelPod("ztunnel-cilium-new", "10.0.0.2")
	ep2, cleanup2 := createTestEndpoint(t, "workload-2", 2)
	defer cleanup2()
	enroll2 := enrollAsync(server, ep2)
	requireEnrollPending(t, enroll2)

	conn, clientZC := dialZDSAt(t, sockPath)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	sendHello(t, conn)
	uids := make(map[string]bool)
	for {
		req := &pb.WorkloadRequest{}
		require.NoError(t, clientZC.readMsg(req))
		if req.GetSnapshotSent() != nil {
			_, err := conn.Write(marshalAck(t, ""))
			require.NoError(t, err)
			break
		}
		require.NotNil(t, req.GetAdd(), "Expected Add, got %T", req.Payload)
		uid := req.GetAdd().GetUid()
		uids[uid] = true
		if uid == "workload-2" {
			requireEnrollPending(t, enroll2)
		}
		_, err := conn.Write(marshalAck(t, ""))
		require.NoError(t, err)
		if uid == "workload-2" {
			require.NoError(t, requireEnrollReturns(t, enroll2))
		}
	}
	require.Equal(t, map[string]bool{"workload-1": true, "workload-2": true}, uids)
}

// TestPrivilegedZDSEnrollmentWaitIsBounded verifies that enrollments of one
// period without a connected ztunnel share a single deadline, so a ztunnel
// that does not connect delays pod creation once, and that a ztunnel that
// received its snapshot starts a new period.
func TestPrivilegedZDSEnrollmentWaitIsBounded(t *testing.T) {
	timeout := 500 * time.Millisecond
	server, sockPath, upsertZtunnelPod := setupEnrollDeliveryTestServer(t, timeout)
	upsertZtunnelPod("ztunnel-cilium-crashing", "10.0.0.1")

	ep1, cleanup1 := createTestEndpoint(t, "workload-1", 1)
	defer cleanup1()
	start := time.Now()
	require.NoError(t, requireEnrollReturns(t, enrollAsync(server, ep1)))
	require.GreaterOrEqual(t, time.Since(start), timeout)

	ep2, cleanup2 := createTestEndpoint(t, "workload-2", 2)
	defer cleanup2()
	start = time.Now()
	require.NoError(t, requireEnrollReturns(t, enrollAsync(server, ep2)))
	require.Less(t, time.Since(start), timeout, "the deadline has passed for this period")

	conn, clientZC := dialZDSAt(t, sockPath)
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	sendHello(t, conn)
	require.Equal(t, map[string]bool{"workload-1": true, "workload-2": true}, expectSnapshot(t, clientZC, conn))
	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool {
		return server.activeConnCount() == 0
	}, 5*time.Second, 25*time.Millisecond)

	// Make the new period's deadline long enough that only the snapshot
	// can release the next enrollment.
	server.enrollDeliveryTimeout = time.Minute
	ep3, cleanup3 := createTestEndpoint(t, "workload-3", 3)
	defer cleanup3()
	enroll3 := enrollAsync(server, ep3)
	requireEnrollPending(t, enroll3)

	reConn, reZC := dialZDSAt(t, sockPath)
	defer reConn.Close()
	require.NoError(t, reConn.SetDeadline(time.Now().Add(30*time.Second)))
	sendHello(t, reConn)
	require.Equal(t, map[string]bool{"workload-1": true, "workload-2": true, "workload-3": true},
		expectSnapshot(t, reZC, reConn))
	require.NoError(t, requireEnrollReturns(t, enroll3))
}

// TestPrivilegedZDSDisenrollReleasesWaitingEnrollment verifies that removing
// an endpoint releases its enrollment that waits for a ztunnel, and that a
// connecting ztunnel does not receive it.
func TestPrivilegedZDSDisenrollReleasesWaitingEnrollment(t *testing.T) {
	server, sockPath, upsertZtunnelPod := setupEnrollDeliveryTestServer(t, time.Minute)
	upsertZtunnelPod("ztunnel-cilium-old", "10.0.0.1")

	ep, cleanup := createTestEndpoint(t, "workload-1", 1)
	defer cleanup()
	enroll := enrollAsync(server, ep)
	requireEnrollPending(t, enroll)

	require.NoError(t, server.DisenrollEndpoint(ep))
	require.NoError(t, requireEnrollReturns(t, enroll))

	conn, clientZC := dialZDSAt(t, sockPath)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	sendHello(t, conn)
	require.Empty(t, expectSnapshot(t, clientZC, conn))
}

// TestPrivilegedZDSConcurrentEnrollmentWaitsForZtunnel verifies that an
// enrollment of an endpoint that is already being enrolled, as when its
// namespace is enrolled while the pod is created, returns only once the first
// enrollment does, so the pod does not start before a ztunnel received it.
func TestPrivilegedZDSConcurrentEnrollmentWaitsForZtunnel(t *testing.T) {
	server, sockPath, upsertZtunnelPod := setupEnrollDeliveryTestServer(t, time.Minute)
	upsertZtunnelPod("ztunnel-cilium-new", "10.0.0.2")

	ep, cleanup := createTestEndpoint(t, "workload-1", 1)
	defer cleanup()
	first := enrollAsync(server, ep)
	requireEnrollPending(t, first)
	second := enrollAsync(server, ep)
	requireEnrollPending(t, second)

	conn, clientZC := dialZDSAt(t, sockPath)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	sendHello(t, conn)
	require.Equal(t, map[string]bool{"workload-1": true}, expectSnapshot(t, clientZC, conn))
	require.NoError(t, requireEnrollReturns(t, first))
	require.NoError(t, requireEnrollReturns(t, second))
}

// TestZDSStartEnrollmentAfterConcurrentEnrollment verifies that an enrollment
// that waited for a concurrent enrollment of the same endpoint enrolls the
// endpoint itself if that enrollment failed, and does not if it succeeded.
func TestZDSStartEnrollmentAfterConcurrentEnrollment(t *testing.T) {
	server := &Server{
		logger:        hivetest.Logger(t),
		endpointCache: make(map[uint16]enrolledEndpoint),
	}
	startAsync := func() <-chan func(error) {
		started := make(chan func(error), 1)
		go func() {
			finish, err := server.startEnrollment(1)
			assert.NoError(t, err)
			started <- finish
		}()
		return started
	}
	requireWaiting := func(started <-chan func(error)) {
		t.Helper()
		select {
		case <-started:
			t.Fatal("did not wait for the concurrent enrollment")
		case <-time.After(100 * time.Millisecond):
		}
	}
	requireStarted := func(started <-chan func(error)) func(error) {
		t.Helper()
		select {
		case finish := <-started:
			return finish
		case <-time.After(5 * time.Second):
			t.Fatal("still waiting after the concurrent enrollment finished")
			return nil
		}
	}

	finish, err := server.startEnrollment(1)
	require.NoError(t, err)
	require.NotNil(t, finish)
	retry := startAsync()
	requireWaiting(retry)
	finish(errors.New("unable to setup iptable rules"))
	finish = requireStarted(retry)
	require.NotNil(t, finish, "the endpoint must be enrolled after the concurrent enrollment failed")

	duplicate := startAsync()
	requireWaiting(duplicate)
	server.endpointCacheMutex.Lock()
	server.endpointCache[1] = enrolledEndpoint{}
	server.endpointCacheMutex.Unlock()
	finish(nil)
	require.Nil(t, requireStarted(duplicate), "the endpoint was enrolled by the concurrent enrollment")
}

// TestZDSSeedResolvesRestoredEndpointsFromPodTable verifies that endpoints
// restored without pod metadata are seeded from the local pod table, unless the
// pod with that name is a different pod.
func TestZDSSeedResolvesRestoredEndpointsFromPodTable(t *testing.T) {
	db := statedb.New()
	pods, err := k8sTables.NewPodTable(db)
	require.NoError(t, err)

	server, _ := setupUnprivilegedZDSTestServer(t, time.Second, func(s *Server) {
		s.db = db
		s.pods = pods
	})

	wtxn := db.WriteTxn(pods)
	for _, pod := range []struct {
		name, uid   string
		annotations map[string]string
	}{
		{name: "restored", uid: "uid-restored"},
		{name: "recreated", uid: "uid-recreated-new"},
		{name: "static", uid: "uid-mirror", annotations: map[string]string{corev1.MirrorPodAnnotationKey: "hash"}},
	} {
		_, _, err := pods.Insert(wtxn, k8sTables.LocalPod{Pod: &slim_corev1.Pod{
			ObjectMeta: slim_metav1.ObjectMeta{
				Name:        pod.name,
				Namespace:   "default",
				UID:         apimachineryTypes.UID(pod.uid),
				Annotations: pod.annotations,
			},
			Spec: slim_corev1.PodSpec{ServiceAccountName: "sa-" + pod.name},
		}})
		require.NoError(t, err)
	}
	wtxn.Commit()

	restoredEndpoint := func(id uint16, name, uid string) *endpoint.Endpoint {
		return &endpoint.Endpoint{ID: id, K8sUID: uid, K8sPodName: name, K8sNamespace: "default"}
	}
	server.SeedInitialSnapshot(
		restoredEndpoint(1, "restored", "uid-restored"),
		restoredEndpoint(2, "recreated", "uid-recreated-old"),
		restoredEndpoint(3, "static", "uid-static"),
	)

	select {
	case <-server.InitialSnapshotSeeded():
	default:
		t.Fatal("initial snapshot should be seeded")
	}

	server.endpointCacheMutex.Lock()
	defer server.endpointCacheMutex.Unlock()
	require.Len(t, server.endpointCache, 2)
	require.Equal(t, "uid-restored", server.endpointCache[1].workload.GetUid())
	require.Equal(t, "sa-restored", server.endpointCache[1].workload.GetWorkloadInfo().GetServiceAccount())
	require.Equal(t, "uid-mirror", server.endpointCache[3].workload.GetUid())
	require.NotContains(t, server.endpointCache, uint16(2), "a recreated pod must not be enrolled as the restored one")
}

func TestZDSSeedSkipsEndpointsDisenrolledBeforeSeeding(t *testing.T) {
	server, _ := setupUnprivilegedZDSTestServer(t, time.Second)

	newEndpoint := func(id uint16, name string) *endpoint.Endpoint {
		ep := &endpoint.Endpoint{ID: id, K8sNamespace: "default", K8sPodName: name, K8sUID: "uid-" + name}
		ep.SetContainerNetnsPath(filepath.Join(t.TempDir(), "missing-netns"))
		ep.SetPod(&slim_corev1.Pod{ObjectMeta: slim_metav1.ObjectMeta{
			Name: name, Namespace: "default", UID: apimachineryTypes.UID("uid-" + name),
		}})
		return ep
	}
	removed := newEndpoint(1, "removed")
	kept := newEndpoint(2, "kept")

	// The endpoint list used for seeding was read before this endpoint was
	// deleted.
	require.NoError(t, server.DisenrollEndpoint(removed))
	server.SeedInitialSnapshot(removed, kept)

	server.endpointCacheMutex.Lock()
	defer server.endpointCacheMutex.Unlock()
	require.Len(t, server.endpointCache, 1)
	require.Same(t, kept, server.endpointCache[2].ep)
}
