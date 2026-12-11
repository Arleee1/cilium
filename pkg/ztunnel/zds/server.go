// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package zds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/cilium/hive/cell"
	"github.com/cilium/statedb"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"

	"github.com/cilium/cilium/pkg/datapath/iptables"
	"github.com/cilium/cilium/pkg/endpoint"
	"github.com/cilium/cilium/pkg/endpointmanager"
	slim_corev1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/api/core/v1"
	k8sTables "github.com/cilium/cilium/pkg/k8s/tables"
	"github.com/cilium/cilium/pkg/lock"
	"github.com/cilium/cilium/pkg/logging/logfields"
	"github.com/cilium/cilium/pkg/netns"
	"github.com/cilium/cilium/pkg/option"
	"github.com/cilium/cilium/pkg/time"
	"github.com/cilium/cilium/pkg/ztunnel/config"
	ztunnelIptables "github.com/cilium/cilium/pkg/ztunnel/iptables"
	"github.com/cilium/cilium/pkg/ztunnel/pb"
)

// errAckError marks a ZDS request that ztunnel received and rejected.
var errAckError = errors.New("ztunnel responded with an ack error")

const (
	// defaultZDSUnixAddress is the default Unix socket address for the ZDS server.
	defaultZDSUnixAddress = "/var/run/cilium/ztunnel.sock"

	defaultReadWriteDeadline = 5 * time.Second
	defaultKeepaliveInterval = 1 * time.Second
	defaultCheckAliveTimeout = 10 * time.Millisecond
	defaultUpdateBufferSize  = 100

	// defaultEnrollDeliveryTimeout bounds how long enrollments wait for a
	// ztunnel to connect while none is connected. It covers ztunnel's maximum
	// reconnect backoff of 15 seconds plus sending the initial snapshot.
	defaultEnrollDeliveryTimeout = 30 * time.Second
)

type ztunnelConn struct {
	id                uint64
	conn              *net.UnixConn
	updates           chan zdsUpdate
	done              chan struct{}
	readWriteDeadline time.Duration
}

func (zc *ztunnelConn) Close() error {
	return zc.conn.Close()
}

func (zc *ztunnelConn) readHello() (*pb.ZdsHello, error) {
	if zc.readWriteDeadline > 0 {
		_ = zc.conn.SetReadDeadline(time.Now().Add(zc.readWriteDeadline))
		defer zc.conn.SetReadDeadline(time.Time{})
	}
	hello := &pb.ZdsHello{}
	if err := zc.readMsg(hello); err != nil {
		return nil, err
	}
	return hello, nil
}

func (zc *ztunnelConn) readResponse() (*pb.WorkloadResponse, error) {
	resp := &pb.WorkloadResponse{}
	if err := zc.readMsg(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (zc *ztunnelConn) readMsg(msg proto.Message) error {
	var buf [1024]byte
	// Use ReadMsgUnix to detect message truncation
	n, _, flags, _, err := zc.conn.ReadMsgUnix(buf[:], nil)
	if err != nil {
		return err
	}

	// Check if message was truncated (MSG_TRUNC flag)
	if flags&unix.MSG_TRUNC != 0 {
		return fmt.Errorf("message truncated: received %d bytes but message was larger than 1024 byte buffer", n)
	}

	return proto.Unmarshal(buf[:n], msg)
}

func (zc *ztunnelConn) sendMsg(req *pb.WorkloadRequest, ns *netns.NetNS) error {
	var rights []byte
	if ns != nil {
		rights = unix.UnixRights(ns.FD())
	}
	data, err := proto.Marshal(req)
	if err != nil {
		return err
	}

	_, _, err = zc.conn.WriteMsgUnix(data, rights, nil)
	return err
}

func (zc *ztunnelConn) sendAndWaitForAck(req *pb.WorkloadRequest, netnsPath string) error {
	var ns *netns.NetNS
	if netnsPath != "" {
		var err error
		ns, err = netns.OpenPinned(netnsPath)
		if err != nil {
			return fmt.Errorf("failed to open netns: %w", err)
		}
		defer ns.Close()
	}

	if zc.readWriteDeadline > 0 {
		_ = zc.conn.SetDeadline(time.Now().Add(zc.readWriteDeadline))
		defer zc.conn.SetDeadline(time.Time{})
	}

	if err := zc.sendMsg(req, ns); err != nil {
		return err
	}

	resp, err := zc.readResponse()
	if err != nil {
		return err
	}

	if resp.GetAck() != nil && resp.GetAck().GetError() != "" {
		return fmt.Errorf("%w: %s", errAckError, resp.GetAck().GetError())
	}

	return nil
}

// checkAlive detects peer closure on an otherwise idle ZDS socket without
// waiting for the next workload update. Because ztunnel never sends
// unsolicited messages, a read timeout confirms the peer is still connected.
func (zc *ztunnelConn) checkAlive(timeout time.Duration) error {
	if err := zc.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	defer zc.conn.SetReadDeadline(time.Time{})

	var buf [1]byte
	n, err := zc.conn.Read(buf[:])
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil
		}
		return err
	}
	if n == 0 {
		return io.EOF
	}
	return fmt.Errorf("unexpected unsolicited data (%d bytes) from ztunnel", n)
}

// PodForEndpoint returns the pod metadata of an endpoint. Restored endpoints
// only receive pod metadata when they are regenerated, so it falls back to the
// local pod table, rejecting a same-name pod whose UID differs from the UID
// recorded for the endpoint at CNI ADD (mirror pods are exempt, matching the
// endpoint metadata fetcher).
func PodForEndpoint(ep *endpoint.Endpoint, db *statedb.DB, pods statedb.Table[k8sTables.LocalPod]) *slim_corev1.Pod {
	if pod := ep.GetPod(); pod != nil {
		return pod
	}
	if db == nil || pods == nil {
		return nil
	}
	namespace, name := ep.GetK8sNamespace(), ep.GetK8sPodName()
	if namespace == "" || name == "" {
		return nil
	}
	localPod, _, found := pods.Get(db.ReadTxn(), k8sTables.PodByName(namespace, name))
	if !found || localPod.Pod == nil {
		return nil
	}
	if ep.K8sUID != "" && ep.K8sUID != string(localPod.GetUID()) {
		if _, mirror := localPod.GetAnnotations()[corev1.MirrorPodAnnotationKey]; !mirror {
			return nil
		}
	}
	return localPod.Pod
}

// IsZtunnelPod reports whether the pod belongs to the ztunnel-cilium DaemonSet
// in the Cilium namespace.
func IsZtunnelPod(pod *slim_corev1.Pod) bool {
	if pod == nil || pod.Namespace != option.Config.K8sNamespace || pod.Labels["app"] != "ztunnel-cilium" {
		return false
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Controller != nil && *owner.Controller && owner.Kind == "DaemonSet" &&
			owner.APIVersion == "apps/v1" && owner.Name == "ztunnel-cilium" {
			return true
		}
	}
	return false
}

func (s *Server) workloadForEndpoint(ep *endpoint.Endpoint) (*pb.AddWorkload, error) {
	pod := PodForEndpoint(ep, s.db, s.pods)
	if pod == nil {
		return nil, fmt.Errorf("endpoint %d has no pod metadata", ep.GetID16())
	}

	return &pb.AddWorkload{
		WorkloadInfo: &pb.WorkloadInfo{
			Namespace:      ep.GetK8sNamespace(),
			Name:           ep.GetK8sPodName(),
			ServiceAccount: pod.Spec.ServiceAccountName,
		},
		Uid: string(pod.GetUID()),
	}, nil
}

type serverParams struct {
	cell.In

	Lifecycle cell.Lifecycle
	Logger    *slog.Logger
	Config    config.Config
	Metrics   *Metrics

	EndpointManager endpointmanager.EndpointManager
	IPTables        iptables.Runner

	DB   *statedb.DB                       `optional:"true"`
	Pods statedb.Table[k8sTables.LocalPod] `optional:"true"`

	// ZDSUnixAddr overrides the default ZDS unix socket address.
	// If empty, config.DefaultZtunnelUnixAddress is used.
	// This field is intended for testing purposes only.
	ZDSUnixAddr string `optional:"true"`
}

type serverOut struct {
	cell.Out
	*Server
	EndpointEnroller
}

// EndpointEnroller allows enrolling and disenrolling endpoints to/from the ztunnel.
type EndpointEnroller interface {
	SeedInitialSnapshot(ep ...*endpoint.Endpoint)
	EnrollEndpoint(ep *endpoint.Endpoint) error
	DisenrollEndpoint(ep *endpoint.Endpoint) error
}

var _ EndpointEnroller = &Server{}

// enrolledEndpoint is the desired ztunnel state for an endpoint. The workload
// is resolved once at enrollment so later snapshots do not depend on pod
// metadata that a restored endpoint may not have yet.
type enrolledEndpoint struct {
	ep       *endpoint.Endpoint
	workload *pb.AddWorkload
	// delivery is settled once a ztunnel connection received the workload.
	// It is nil for seeded endpoints, as nothing waits for them.
	delivery *enrollDelivery
}

// enrollDelivery lets EnrollEndpoint wait until a ztunnel that connects later
// receives the workload in its initial snapshot.
type enrollDelivery struct {
	once sync.Once
	done chan struct{}
	err  error
}

func newEnrollDelivery() *enrollDelivery {
	return &enrollDelivery{done: make(chan struct{})}
}

// settle records whether a ztunnel accepted the workload, or that nothing is
// left to wait for. Only the first call has an effect.
func (d *enrollDelivery) settle(err error) {
	if d == nil {
		return
	}
	d.once.Do(func() {
		d.err = err
		close(d.done)
	})
}

// enrollment is an enrollment in progress. err is set before done is closed.
type enrollment struct {
	done chan struct{}
	err  error
}

type Server struct {
	l      *net.UnixListener
	logger *slog.Logger

	db   *statedb.DB
	pods statedb.Table[k8sTables.LocalPod]

	// endpointCache is the desired state replayed to every new connection.
	// Lock ordering: always acquire endpointCacheMutex before connsMutex.
	endpointCache      map[uint16]enrolledEndpoint
	endpointCacheMutex lock.Mutex
	// disenrolledBeforeSeed records endpoints disenrolled before the initial
	// snapshot was seeded, so a seed built from an older endpoint list cannot
	// re-add them. Protected by endpointCacheMutex.
	disenrolledBeforeSeed map[*endpoint.Endpoint]struct{}
	// enrolling holds the enrollments in progress by endpoint ID. Protected by
	// endpointCacheMutex.
	enrolling map[uint16]*enrollment

	conns      map[uint64]*ztunnelConn
	connsMutex lock.Mutex
	nextConnID uint64

	initialSnapshotSeeded chan struct{}
	metrics               *Metrics
	iptables              iptables.Runner

	readWriteDeadline time.Duration
	keepaliveInterval time.Duration
	checkAliveTimeout time.Duration

	updateBufferSize int
	// updateEnqueueTimeout bounds how long a broadcast waits for a connection
	// to accept an update before closing it to force a resynchronization.
	// Zero waits until the connection accepts the update or closes.
	updateEnqueueTimeout time.Duration

	// enrollDeliveryTimeout bounds how long EnrollEndpoint waits for a ztunnel
	// to receive a workload that no connected ztunnel acknowledged. Zero does
	// not wait.
	enrollDeliveryTimeout time.Duration
	// deliveryDeadline is shared by all enrollments that wait while no ztunnel
	// has received its initial snapshot. Protected by connsMutex.
	deliveryDeadline time.Time
	// stop is closed when the server stops.
	stop <-chan struct{}
}

type zdsUpdate struct {
	request   *pb.WorkloadRequest
	netnsPath string     // Path to network namespace; empty string if no netns needed
	errCh     chan error // Channel to signal if the update was sent successfully
}

// newZDSServer creates a new ZDS (Ztunnel Discovery Service) server that communicates
// with ztunnel over a Unix domain socket. For details on the ZDS protocol, see
// pkg/ztunnel/pb/zds_ztunnel.proto.
func newZDSServer(p serverParams) serverOut {
	if !p.Config.EnableZTunnel {
		return serverOut{}
	}
	if p.Metrics == nil {
		p.Metrics = NewMetrics()
	}
	p.Metrics.Enable()
	server := &Server{
		logger:                p.Logger,
		db:                    p.DB,
		pods:                  p.Pods,
		endpointCache:         make(map[uint16]enrolledEndpoint),
		conns:                 make(map[uint64]*ztunnelConn),
		initialSnapshotSeeded: make(chan struct{}),
		metrics:               p.Metrics,
		iptables:              p.IPTables,
		readWriteDeadline:     defaultReadWriteDeadline,
		keepaliveInterval:     defaultKeepaliveInterval,
		checkAliveTimeout:     defaultCheckAliveTimeout,
		updateBufferSize:      defaultUpdateBufferSize,
		updateEnqueueTimeout:  defaultReadWriteDeadline,
		enrollDeliveryTimeout: defaultEnrollDeliveryTimeout,
	}

	zdsUnixAddr := defaultZDSUnixAddress
	if p.ZDSUnixAddr != "" {
		zdsUnixAddr = p.ZDSUnixAddr
	}

	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	server.stop = ctx.Done()
	p.Lifecycle.Append(cell.Hook{
		OnStart: func(hc cell.HookContext) error {
			if !strings.HasPrefix(zdsUnixAddr, "@") {
				if err := os.RemoveAll(zdsUnixAddr); err != nil {
					return err
				}
				if err := os.MkdirAll(path.Dir(zdsUnixAddr), 0755); err != nil {
					return fmt.Errorf("failed to create ztunnel unix addr directory: %w", err)
				}
			}

			resolvedAddr, err := net.ResolveUnixAddr("unixpacket", zdsUnixAddr)
			if err != nil {
				return fmt.Errorf("failed to resolve ztunnel unix addr: %w", err)
			}

			server.l, err = net.ListenUnix("unixpacket", resolvedAddr)
			if err != nil {
				return fmt.Errorf("failed to listen on ztunnel unix addr: %w", err)
			}

			if !strings.HasPrefix(zdsUnixAddr, "@") {
				if err := os.Chmod(zdsUnixAddr, 0o600); err != nil {
					server.l.Close()
					return fmt.Errorf("failed to chmod ztunnel unix socket: %w", err)
				}
			}

			wg.Go(func() {
				server.Serve(ctx)
			})

			return nil
		},
		OnStop: func(hc cell.HookContext) error {
			cancel()
			wg.Wait()
			return nil
		},
	})

	out := serverOut{
		Server:           server,
		EndpointEnroller: server,
	}

	return out
}

func (s *Server) addConn(zc *ztunnelConn) {
	s.connsMutex.Lock()
	s.nextConnID++
	zc.id = s.nextConnID
	s.conns[zc.id] = zc
	s.connsMutex.Unlock()
}

func (s *Server) removeConn(zc *ztunnelConn) {
	s.connsMutex.Lock()
	delete(s.conns, zc.id)
	s.connsMutex.Unlock()
}

func (s *Server) snapshotConns() []*ztunnelConn {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()

	conns := make([]*ztunnelConn, 0, len(s.conns))
	for _, zc := range s.conns {
		conns = append(conns, zc)
	}
	return conns
}

func (s *Server) activeConnCount() int {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	return len(s.conns)
}

// InitialSnapshotSeeded is closed once the initial snapshot has been seeded
// and new ztunnel connections can be served.
func (s *Server) InitialSnapshotSeeded() <-chan struct{} {
	return s.initialSnapshotSeeded
}

func (s *Server) Serve(ctx context.Context) {
	// Start a goroutine to close the listener when the context is canceled.
	// This will cause Accept() to return an error, unblocking the main loop.
	go func() {
		<-ctx.Done()
		s.l.Close()
	}()

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		conn, err := s.l.AcceptUnix()
		if err != nil {
			// If the context is done, this is an expected error on shutdown.
			if ctx.Err() != nil {
				return
			}
			s.logger.Error("failed to accept connection", logfields.Error, err)
			return
		}

		// Allow overlapping ZDS connections during rolling replacement so the
		// replacement ztunnel can receive the full snapshot and become ready
		// while the outgoing ztunnel keeps serving and drains on SIGTERM.
		zc := &ztunnelConn{
			conn:              conn,
			updates:           make(chan zdsUpdate, s.updateBufferSize),
			done:              make(chan struct{}),
			readWriteDeadline: s.readWriteDeadline,
		}

		wg.Go(func() {
			if err := s.handleConn(ctx, zc); err != nil {
				s.logger.Error("failed to handle connection", logfields.Error, err)
			}
		})
	}
}

func (s *Server) handleConn(ctx context.Context, zc *ztunnelConn) error {
	defer zc.Close()
	s.metrics.ConnectionActive.Inc()
	defer s.metrics.ConnectionActive.Dec()

	s.logger.Info("new ztunnel connection")

	hello, err := zc.readHello()
	if err != nil {
		return fmt.Errorf("failed to read hello from ztunnel: %w", err)
	}
	s.logger.Info("received hello from ztunnel", logfields.Version, hello.GetVersion())

	// Wait for initial snapshot to be seeded
	s.logger.Info("waiting for initial snapshot to be seeded")
	select {
	case <-s.initialSnapshotSeeded:
	case <-ctx.Done():
		s.logger.Info("context cancelled while waiting for initial snapshot")
		return nil
	}
	s.logger.Info("initial snapshot seeded, sending to ztunnel")

	// Atomically snapshot enrolled endpoints and register this connection so no
	// concurrent enrollment or disenrollment is missed between the snapshot and
	// live update delivery.
	s.endpointCacheMutex.Lock()
	snapshot := make([]enrolledEndpoint, 0, len(s.endpointCache))
	for _, entry := range s.endpointCache {
		snapshot = append(snapshot, entry)
	}
	s.addConn(zc)
	s.endpointCacheMutex.Unlock()

	defer func() {
		s.removeConn(zc)
		close(zc.done)
	}()

	// Send the initial snapshot to this connection without holding endpointCacheMutex.
	if err := s.sendInitialSnapshot(zc, snapshot); err != nil {
		return fmt.Errorf("failed to send initial snapshot: %w", err)
	}
	s.connsMutex.Lock()
	s.deliveryDeadline = time.Time{}
	s.connsMutex.Unlock()
	s.logger.Info("initial snapshot sent, processing updates")

	ticker := time.NewTicker(s.keepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case update := <-zc.updates:
			err := zc.sendAndWaitForAck(update.request, update.netnsPath)
			if update.errCh != nil {
				update.errCh <- err
				close(update.errCh)
			}
			if err != nil {
				return fmt.Errorf("failed to send update: %w", err)
			}

		case <-ticker.C:
			if err := zc.checkAlive(s.checkAliveTimeout); err != nil {
				if errors.Is(err, io.EOF) {
					s.logger.Info("ztunnel connection closed by peer")
					return nil
				}
				return fmt.Errorf("ztunnel connection keepalive failed: %w", err)
			}

		case <-ctx.Done():
			s.logger.Info("context cancelled, closing ztunnel connection")
			return nil
		}
	}
}

// broadcastUpdate fans out a workload update to every active ztunnel connection.
// During rolling replacement, an outgoing ztunnel may close while the replacement
// succeeds; the update is delivered as long as at least one active connection
// ACKs, which acked reports. Otherwise err holds the first rejection by
// ztunnel or, failing that, the first delivery error; it is nil when there is
// no connection.
// Callers must record the update in endpointCache first: every connection
// either ACKs the update or is closed, and a reconnecting ztunnel receives the
// update in its snapshot.
func (s *Server) broadcastUpdate(conns []*ztunnelConn, req *pb.WorkloadRequest, netnsPath string) (acked bool, err error) {
	if len(conns) == 0 {
		return false, nil
	}

	type pendingResult struct {
		zc    *ztunnelConn
		errCh chan error
	}

	results := make([]pendingResult, 0, len(conns))
	var firstErr, firstRejection error
	succeeded := 0
	recordErr := func(err error) {
		if errors.Is(err, errAckError) {
			if firstRejection == nil {
				firstRejection = err
			}
		} else if firstErr == nil {
			firstErr = err
		}
	}

	for _, zc := range conns {
		errCh := make(chan error, 1)
		update := zdsUpdate{
			request:   req,
			netnsPath: netnsPath,
			errCh:     errCh,
		}

		var enqueueTimer *time.Timer
		var timeoutCh <-chan time.Time
		if s.updateEnqueueTimeout > 0 {
			enqueueTimer = time.NewTimer(s.updateEnqueueTimeout)
			timeoutCh = enqueueTimer.C
		}

		select {
		case zc.updates <- update:
			results = append(results, pendingResult{zc: zc, errCh: errCh})
		case <-zc.done:
			recordErr(fmt.Errorf("ztunnel connection %d closed before receiving update", zc.id))
		case <-timeoutCh:
			// The update is already in endpointCache, so closing the stalled
			// connection makes ztunnel reconnect and receive it in a fresh
			// snapshot. Leaving the connection open would let it miss the
			// update while an ACK from another connection hides the gap.
			s.logger.Warn("Closing stalled ztunnel connection to force resynchronization",
				logfields.Duration, s.updateEnqueueTimeout,
			)
			zc.Close()
			recordErr(fmt.Errorf("timed out enqueueing update to ztunnel connection %d", zc.id))
		}

		if enqueueTimer != nil {
			enqueueTimer.Stop()
		}
	}

	for _, res := range results {
		select {
		case err := <-res.errCh:
			if err == nil {
				succeeded++
			} else {
				s.logger.Debug("failed to send ZDS update to connection",
					logfields.Error, err,
				)
				recordErr(err)
			}
		case <-res.zc.done:
			// Check if an error was already delivered right before done closed.
			select {
			case err := <-res.errCh:
				if err == nil {
					succeeded++
				} else {
					recordErr(err)
				}
			default:
				recordErr(fmt.Errorf("ztunnel connection %d closed while awaiting ack", res.zc.id))
			}
		}
	}

	if succeeded > 0 {
		return true, nil
	}
	if firstRejection != nil {
		return false, firstRejection
	}
	return false, firstErr
}

func (s *Server) EnrollEndpoint(ep *endpoint.Endpoint) (err error) {
	s.logger.Info("enrolling endpoint to ztunnel", logfields.EndpointID, ep.GetID16())
	s.metrics.EnrollmentTotal.Inc()

	finish, err := s.startEnrollment(ep.GetID16())
	if err != nil {
		return err
	}
	if finish == nil {
		s.logger.Info("endpoint already in ztunnel", logfields.EndpointID, ep.GetID16())
		return nil
	}
	defer func() { finish(err) }()

	ns, err := netns.OpenPinned(ep.GetContainerNetnsPath())
	if err != nil {
		s.metrics.EnrollmentFailures.WithLabelValues("netns_failed").Inc()
		s.logger.Error("failed to open netns file",
			logfields.EndpointID, ep.GetID16(),
			logfields.Error, err,
		)
		return err
	}
	defer ns.Close()

	if err = ns.Do(func() error {
		return ztunnelIptables.CreateInPodRules(s.logger, s.iptables, option.Config.EnableIPv4, option.Config.EnableIPv6)
	}); err != nil {
		s.metrics.EnrollmentFailures.WithLabelValues("iptables_failed").Inc()
		return fmt.Errorf("unable to setup iptable rules for ztunnel inpod mode: %w", err)
	}

	workload, err := s.workloadForEndpoint(ep)
	if err != nil {
		s.metrics.EnrollmentFailures.WithLabelValues("conversion_failed").Inc()
		s.logger.Error("failed to convert endpoint to workload",
			logfields.EndpointID, ep.GetID16(),
			logfields.Error, err,
		)
		return err
	}

	req := &pb.WorkloadRequest{
		Payload: &pb.WorkloadRequest_Add{
			Add: workload,
		},
	}

	// Record in cache and capture active connections atomically so a connection
	// registering concurrently sees the endpoint either in its snapshot or via broadcast.
	s.endpointCacheMutex.Lock()
	if _, ok := s.endpointCache[ep.GetID16()]; ok {
		s.endpointCacheMutex.Unlock()
		s.logger.Info("endpoint already in ztunnel", logfields.EndpointID, ep.GetID16())
		return nil
	}
	delivery := newEnrollDelivery()
	s.endpointCache[ep.GetID16()] = enrolledEndpoint{ep: ep, workload: workload, delivery: delivery}
	conns := s.snapshotConns()
	s.endpointCacheMutex.Unlock()

	// Keep the endpoint cached whatever the outcome: nothing retries an
	// enrollment triggered by endpoint creation, and every connection that did
	// not ACK has been closed, so ztunnel receives the endpoint in its next
	// snapshot.
	acked, err := s.broadcastUpdate(conns, req, ep.GetContainerNetnsPath())
	if acked {
		return nil
	}
	if !errors.Is(err, errAckError) {
		err = s.awaitDelivery(ep, delivery, err)
	}
	if err != nil {
		s.metrics.EnrollmentFailures.WithLabelValues("send_failed").Inc()
		return fmt.Errorf("sending update failed: %w", err)
	}

	return nil
}

// startEnrollment registers an enrollment of the endpoint with the given ID.
// It returns the function that unregisters it with the enrollment result, or
// nil if the endpoint is already enrolled. It first waits for a concurrent
// enrollment of the same endpoint, which may still wait for a ztunnel to
// receive the endpoint, so that the caller does not let the pod start before
// that. It retries when the concurrent enrollment failed.
func (s *Server) startEnrollment(id uint16) (func(error), error) {
	for {
		s.endpointCacheMutex.Lock()
		cur, ok := s.enrolling[id]
		if !ok {
			break
		}
		s.endpointCacheMutex.Unlock()

		s.logger.Info("waiting for a concurrent enrollment of the endpoint",
			logfields.EndpointID, id,
		)
		select {
		case <-cur.done:
		case <-s.stop:
			return nil, errors.New("ztunnel server stopped")
		}
		if cur.err == nil {
			return nil, nil
		}
	}
	defer s.endpointCacheMutex.Unlock()

	if _, ok := s.endpointCache[id]; ok {
		return nil, nil
	}
	if s.enrolling == nil {
		s.enrolling = make(map[uint16]*enrollment)
	}
	e := &enrollment{done: make(chan struct{})}
	s.enrolling[id] = e
	return func(err error) {
		s.endpointCacheMutex.Lock()
		delete(s.enrolling, id)
		s.endpointCacheMutex.Unlock()
		e.err = err
		close(e.done)
	}, nil
}

// awaitDelivery waits until a ztunnel that connects later receives a workload
// that no connected ztunnel acknowledged, so a new pod does not start while
// its traffic is redirected to a ztunnel that does not serve it. The caller
// blocks pod creation meanwhile, so it only waits after the initial snapshot
// is seeded, while a ztunnel pod that can connect runs on the node, and until
// a deadline shared by every enrollment of the same disconnected period. It
// returns the delivery result, or sendErr if it gives up.
func (s *Server) awaitDelivery(ep *endpoint.Endpoint, d *enrollDelivery, sendErr error) error {
	if d == nil || s.enrollDeliveryTimeout <= 0 {
		return sendErr
	}
	select {
	case <-s.initialSnapshotSeeded:
	default:
		return sendErr
	}
	if !s.localZtunnelPodRunning() {
		return sendErr
	}
	wait := time.Until(s.enrollDeliveryDeadline())
	if wait <= 0 {
		return sendErr
	}

	s.logger.Info("waiting for a ztunnel to receive the enrollment",
		logfields.EndpointID, ep.GetID16(),
		logfields.Duration, wait,
	)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-d.done:
		return d.err
	case <-timer.C:
		s.logger.Warn("no ztunnel received the enrollment in time, it will be sent when ztunnel connects",
			logfields.EndpointID, ep.GetID16(),
		)
		return sendErr
	case <-s.stop:
		return sendErr
	}
}

// enrollDeliveryDeadline returns the deadline of the current period without a
// ztunnel that received its initial snapshot, starting it if needed.
func (s *Server) enrollDeliveryDeadline() time.Time {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	if s.deliveryDeadline.IsZero() {
		s.deliveryDeadline = time.Now().Add(s.enrollDeliveryTimeout)
	}
	return s.deliveryDeadline
}

// localZtunnelPodRunning reports whether a ztunnel pod that is not being
// deleted has its network set up on this node, so it can connect without
// first creating an endpoint, which waiting enrollments would block. It
// assumes so when the pod table is not available.
func (s *Server) localZtunnelPodRunning() bool {
	if s.db == nil || s.pods == nil {
		return true
	}
	for pod := range s.pods.All(s.db.ReadTxn()) {
		if pod.Pod == nil || !IsZtunnelPod(pod.Pod) || pod.DeletionTimestamp != nil || pod.Status.PodIP == "" {
			continue
		}
		if pod.Status.Phase == slim_corev1.PodSucceeded || pod.Status.Phase == slim_corev1.PodFailed {
			continue
		}
		return true
	}
	return false
}

// removeInPodRules skips cleanup when the runtime has already removed the netns.
func (s *Server) removeInPodRules(ep *endpoint.Endpoint) error {
	ns, err := netns.OpenPinned(ep.GetContainerNetnsPath())
	if errors.Is(err, os.ErrNotExist) {
		s.logger.Info("netns already gone, skipping in-pod cleanup during disenroll",
			logfields.EndpointID, ep.GetID16(),
		)
		return nil
	}
	if err != nil {
		s.logger.Error("failed to open netns file",
			logfields.EndpointID, ep.GetID16(),
			logfields.Error, err,
		)
		return err
	}
	defer ns.Close()

	if err := ns.Do(func() error {
		return ztunnelIptables.DeleteInPodRules(s.iptables, option.Config.EnableIPv4, option.Config.EnableIPv6)
	}); err != nil {
		return fmt.Errorf("unable to remove iptable rules for ztunnel inpod mode: %w", err)
	}
	return nil
}

func (s *Server) DisenrollEndpoint(ep *endpoint.Endpoint) error {
	s.logger.Info("disenrolling endpoint from ztunnel", logfields.EndpointID, ep.GetID16())

	if err := s.removeInPodRules(ep); err != nil {
		return err
	}

	// Delete the workload ztunnel was given for this endpoint. An entry under
	// the same ID that belongs to another endpoint is left in place.
	s.endpointCacheMutex.Lock()
	var uid string
	if entry, ok := s.endpointCache[ep.GetID16()]; ok && entry.ep == ep {
		uid = entry.workload.GetUid()
		delete(s.endpointCache, ep.GetID16())
		// Nothing is left to deliver to an enrollment still waiting.
		entry.delivery.settle(nil)
	}
	select {
	case <-s.initialSnapshotSeeded:
	default:
		if s.disenrolledBeforeSeed == nil {
			s.disenrolledBeforeSeed = make(map[*endpoint.Endpoint]struct{})
		}
		s.disenrolledBeforeSeed[ep] = struct{}{}
	}
	conns := s.snapshotConns()
	s.endpointCacheMutex.Unlock()

	if uid == "" {
		if pod := ep.GetPod(); pod != nil {
			uid = string(pod.GetUID())
		} else {
			uid = ep.K8sUID
		}
	}
	if uid == "" {
		s.logger.Error("endpoint has no pod metadata, cannot disenroll",
			logfields.EndpointID, ep.GetID16(),
		)
		return fmt.Errorf("endpoint %d has no pod metadata", ep.GetID16())
	}

	req := &pb.WorkloadRequest{
		Payload: &pb.WorkloadRequest_Del{
			Del: &pb.DelWorkload{
				Uid: uid,
			},
		},
	}

	if _, err := s.broadcastUpdate(conns, req, ""); err != nil {
		return fmt.Errorf("sending update failed: %w", err)
	}

	return nil
}

// SeedInitialSnapshot seeds the initial snapshot that will be sent to each new ztunnel connection.
// This should be called once to provide the initial state. Each new connection will automatically
// receive this snapshot, solving the reconnection problem. Endpoints enrolled before seeding are
// kept, while endpoints disenrolled before seeding and endpoints whose workload cannot be
// resolved are skipped.
func (s *Server) SeedInitialSnapshot(eps ...*endpoint.Endpoint) {
	s.logger.Info("seeding initial snapshot")

	entries := make([]enrolledEndpoint, 0, len(eps))
	for _, ep := range eps {
		workload, err := s.workloadForEndpoint(ep)
		if err != nil {
			s.logger.Warn("skipping endpoint in initial snapshot",
				logfields.EndpointID, ep.GetID16(),
				logfields.Error, err,
			)
			continue
		}
		entries = append(entries, enrolledEndpoint{ep: ep, workload: workload})
	}

	s.endpointCacheMutex.Lock()
	defer s.endpointCacheMutex.Unlock()

	for _, entry := range entries {
		if _, ok := s.endpointCache[entry.ep.GetID16()]; ok {
			continue
		}
		if _, removed := s.disenrolledBeforeSeed[entry.ep]; removed {
			s.logger.Info("skipping endpoint disenrolled before the initial snapshot",
				logfields.EndpointID, entry.ep.GetID16(),
			)
			continue
		}
		s.endpointCache[entry.ep.GetID16()] = entry
	}
	s.disenrolledBeforeSeed = nil

	close(s.initialSnapshotSeeded)
	s.logger.Info("initial snapshot seeded", logfields.Endpoints, len(s.endpointCache))
}

// sendInitialSnapshot sends the snapshot of enrolled endpoints to the given connection.
// This is called by handleConn for each new connection without holding endpointCacheMutex.
func (s *Server) sendInitialSnapshot(zc *ztunnelConn, snapshot []enrolledEndpoint) error {
	for _, entry := range snapshot {
		ep := entry.ep
		ns, err := netns.OpenPinned(ep.GetContainerNetnsPath())
		if errors.Is(err, os.ErrNotExist) {
			s.logger.Warn("skipping endpoint with missing netns during initial snapshot",
				logfields.EndpointID, ep.GetID16(),
			)
			s.endpointCacheMutex.Lock()
			if cur, ok := s.endpointCache[ep.GetID16()]; ok && cur.ep == ep {
				delete(s.endpointCache, ep.GetID16())
			}
			s.endpointCacheMutex.Unlock()
			entry.delivery.settle(fmt.Errorf("endpoint netns is gone: %w", err))
			continue
		}
		if err != nil {
			s.logger.Error("failed to open netns file",
				logfields.EndpointID, ep.GetID16(),
				logfields.Error, err,
			)
			return err
		}

		if err = ns.Do(func() error {
			return ztunnelIptables.CreateInPodRules(s.logger, s.iptables, option.Config.EnableIPv4, option.Config.EnableIPv6)
		}); err != nil {
			ns.Close()
			return fmt.Errorf("unable to setup iptable rules for ztunnel inpod mode: %w", err)
		}
		ns.Close()

		req := &pb.WorkloadRequest{
			Payload: &pb.WorkloadRequest_Add{
				Add: entry.workload,
			},
		}

		if err := zc.sendAndWaitForAck(req, ep.GetContainerNetnsPath()); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				s.logger.Warn("skipping endpoint whose netns vanished before send",
					logfields.EndpointID, ep.GetID16(),
					logfields.Error, err,
				)
				entry.delivery.settle(err)
				continue
			}
			if errors.Is(err, errAckError) {
				// ztunnel retries a workload it failed to add and reports not
				// ready meanwhile. Aborting here would make every reconnect
				// fail on the same endpoint and withhold the snapshot from all
				// other workloads.
				s.logger.Warn("ztunnel rejected endpoint in initial snapshot",
					logfields.EndpointID, ep.GetID16(),
					logfields.Error, err,
				)
				entry.delivery.settle(err)
				continue
			}
			return fmt.Errorf("failed to send endpoint message: %w", err)
		}
		entry.delivery.settle(nil)
	}

	req := &pb.WorkloadRequest{
		Payload: &pb.WorkloadRequest_SnapshotSent{
			SnapshotSent: &pb.SnapshotSent{},
		},
	}

	if err := zc.sendAndWaitForAck(req, ""); err != nil {
		return fmt.Errorf("failed to send snapshot message: %w", err)
	}

	return nil
}
