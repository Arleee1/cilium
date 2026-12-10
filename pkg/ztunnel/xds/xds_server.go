// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package xds

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	"github.com/cilium/statedb"

	"github.com/cilium/cilium/pkg/ztunnel/ca"
	"github.com/cilium/cilium/pkg/ztunnel/pb"
	"github.com/cilium/cilium/pkg/ztunnel/table"

	v3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"

	"github.com/cilium/cilium/pkg/endpointmanager"
	"github.com/cilium/cilium/pkg/k8s/watchers"
	"github.com/cilium/cilium/pkg/logging/logfields"
	"github.com/cilium/cilium/pkg/time"
)

const (
	// xdsTypeURLAddress is the Aggregated Discovery Service (ADS) type URL
	// signaling a subscription to workload and services.
	xdsTypeURLAddress = "type.googleapis.com/istio.workload.Address"
	// xdsTypeURLAuthorization is the type URL signaling a subscription to
	// authorization policies.
	xdsTypeURLAuthorization = "type.googleapis.com/istio.security.Authorization"
	controlSocket           = "/var/run/cilium/ztunnel-control/grpc.sock"
)

var _ v3.AggregatedDiscoveryServiceServer = (*Server)(nil)

// Server is the xDS control plane for the stand-alone ztunnel proxy.
//
// It sends workload and service discovery events to ztunnel. The
// certificate-signing handler lives in pkg/ztunnel/ca; Server registers it on
// the same gRPC server alongside the ADS handler.
type Server struct {
	g                         *grpc.Server
	log                       *slog.Logger
	epManager                 endpointmanager.EndpointManager
	k8sCiliumEndpointsWatcher *watchers.K8sCiliumEndpointsWatcher
	db                        *statedb.DB
	enrolledNamespaceTable    statedb.RWTable[*table.EnrolledNamespace]
	endpointEventChan         chan *EndpointEvent
	mu                        sync.Mutex
	subscribers               map[chan *EndpointEvent]context.CancelFunc
	stopped                   bool
	stop                      chan struct{}
	wg                        sync.WaitGroup
	metrics                   *Metrics
	v3.UnimplementedAggregatedDiscoveryServiceServer
}

func newServer(
	log *slog.Logger,
	db *statedb.DB,
	EPManager endpointmanager.EndpointManager,
	k8sCiliumEndpointsWatcher *watchers.K8sCiliumEndpointsWatcher,
	enrolledNamespaceTable statedb.RWTable[*table.EnrolledNamespace],
	endpointEventChanBufferSize int,
	metrics *Metrics,
) *Server {
	return &Server{
		log:                       log,
		k8sCiliumEndpointsWatcher: k8sCiliumEndpointsWatcher,
		epManager:                 EPManager,
		endpointEventChan:         make(chan *EndpointEvent, endpointEventChanBufferSize),
		subscribers:               make(map[chan *EndpointEvent]context.CancelFunc),
		stop:                      make(chan struct{}),
		db:                        db,
		enrolledNamespaceTable:    enrolledNamespaceTable,
		metrics:                   metrics,
	}
}

// Serve will create the listening gRPC service and register the required xDS
// and certificate-signing endpoints.
//
// If Serve returns without an error the gRPC server is launched within a new
// go routine.
//
// Server.GracefulStop() can be used to kill the running gRPC server.
func (x *Server) Serve() error {
	var err error

	// Note: this initialization could technically be done during
	// construction, but due to hive/cell needing construction to happen
	// without side effects, do it right before serving.
	caSrv, err := ca.NewServer(x.log, x.epManager)
	if err != nil {
		return fmt.Errorf("failed to initialize CA: %w", err)
	}

	creds, err := ca.LoadServerTLSCredentials()
	if err != nil {
		return fmt.Errorf("failed to create gRPC TLS credentials: %w", err)
	}

	// keepalive options match config values from:
	// https://github.com/istio/istio/blob/b68cd04f9f132c1361d62eb14125e915e8011428/pkg/keepalive/options.go#L45
	// Without these, our grpc server will eventually send a Go Away message to ztunnel, killing the connection.
	grpcOptions := []grpc.ServerOption{
		grpc.Creds(creds),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime: 15 * time.Second,
		}),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:                  30 * time.Second,
			Timeout:               10 * time.Second,
			MaxConnectionAge:      time.Duration(math.MaxInt64), // INFINITY
			MaxConnectionAgeGrace: 10 * time.Second,
		}),
	}

	x.g = grpc.NewServer(grpcOptions...)

	pb.RegisterIstioCertificateServiceServer(x.g, caSrv)
	v3.RegisterAggregatedDiscoveryServiceServer(x.g, x)

	legacy, err := net.Listen("tcp", "127.0.0.1:15012")
	if err != nil {
		return err
	}
	local, err := ListenControlSocket(controlSocket)
	if err != nil {
		legacy.Close()
		return err
	}

	x.wg.Go(x.dispatch)
	for _, listener := range []net.Listener{legacy, local} {
		x.wg.Go(func() {
			if err := x.g.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
				x.log.Error("gRPC server error", logfields.Error, err)
			}
		})
	}
	return nil
}

// ListenControlSocket listens on a unix socket at path that only root can
// connect to, inside a directory that only root can access. It replaces a stale
// socket left behind by a previous agent, but refuses to replace other files.
func ListenControlSocket(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to replace non-socket file %s", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func (x *Server) dispatch() {
	for {
		select {
		case <-x.stop:
			return
		case event, open := <-x.endpointEventChan:
			if !open {
				return
			}
			x.mu.Lock()
			for ch, cancel := range x.subscribers {
				select {
				case ch <- event:
				default:
					// A client must resync rather than miss a namespace policy change.
					x.log.Warn("Reconnecting stalled ztunnel discovery stream")
					cancel()
					delete(x.subscribers, ch)
				}
			}
			x.mu.Unlock()
		}
	}
}

// GracefulStop halts the server gracefully, returning a nil error from the
// underlying gRPC server.
//
// This is useful to kill the server without producing a conflated error that
// would occur when net.Listen() returns an error.
func (x *Server) GracefulStop() {
	x.mu.Lock()
	if !x.stopped {
		x.stopped = true
		close(x.stop)
		for _, cancel := range x.subscribers {
			cancel()
		}
	}
	x.mu.Unlock()
	if x.g != nil {
		x.g.GracefulStop()
	}
	x.wg.Wait()
}

func (x *Server) StreamAggregatedResources(stream v3.AggregatedDiscoveryService_StreamAggregatedResourcesServer) error {
	x.log.Debug("received StreamAggregatedResources request")
	return fmt.Errorf("unimplemented")
}

// DeltaAggregatedResources is a bidi stream initialization method. zTunnel
// receives Workload, Service, and Authorization policy events via this stream.
//
// This handler runs in its own goroutine.
//
// When zTunnel connects to our xDS server this method is invoked to initialize
// a gRPC stream. The method's lifespan is directly tied to the gRPC stream and
// the stream will close when this method returns.
//
// We create a StreamProcessor structure to handle the interaction between
// Cilium and the zTunnel proxy.
func (x *Server) DeltaAggregatedResources(stream v3.AggregatedDiscoveryService_DeltaAggregatedResourcesServer) error {
	x.log.Debug("received DeltaAggregatedResources request")

	// check out stream context, just incase the client immediately closed it,
	// we won't do any work in that case.
	if stream.Context().Err() != nil {
		x.log.Info("stream context immediately canceld, aborting stream initialization")
		return stream.Context().Err()
	}

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	events := make(chan *EndpointEvent, max(64, cap(x.endpointEventChan)))
	x.mu.Lock()
	if x.stopped {
		x.mu.Unlock()
		return context.Canceled
	}
	x.subscribers[events] = cancel
	x.mu.Unlock()
	defer func() {
		x.mu.Lock()
		delete(x.subscribers, events)
		x.mu.Unlock()
	}()
	params := StreamProcessorParams{
		StreamCtx:                 ctx,
		Stream:                    stream,
		StreamRecv:                make(chan *v3.DeltaDiscoveryRequest, 1),
		EndpointEventRecv:         events,
		K8sCiliumEndpointsWatcher: x.k8sCiliumEndpointsWatcher,
		Log:                       x.log,
		DB:                        x.db,
		EnrolledNamespaceTable:    x.enrolledNamespaceTable,
		Metrics:                   x.metrics,
	}

	x.log.Debug("begin processing DeltaAggregatedResources stream")
	sp := NewStreamProcessor(&params)
	// blocks until stream's context is killed.
	sp.Start()

	return ctx.Err()
}
