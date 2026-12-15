// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

// Package handoff tells a terminating ztunnel pod whether another ztunnel pod
// on the same node is ready to take over the traffic of the enrolled workloads.
//
// Every ztunnel pod that the local agent enrolled workloads into holds
// listeners inside the network namespaces of those workloads. A ztunnel pod
// that stops before its replacement is ready leaves new connections of these
// workloads without a listener. The ztunnel pod therefore runs a preStop hook
// that polls this server until a replacement is ready, so the ztunnel process
// only receives SIGTERM, and starts draining, once another ready ztunnel pod
// holds the listeners.
package handoff

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"

	"github.com/cilium/hive/cell"
	"github.com/cilium/statedb"

	slim_corev1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/api/core/v1"
	k8sTables "github.com/cilium/cilium/pkg/k8s/tables"
	"github.com/cilium/cilium/pkg/lock"
	"github.com/cilium/cilium/pkg/logging/logfields"
	"github.com/cilium/cilium/pkg/time"
	"github.com/cilium/cilium/pkg/ztunnel/config"
	"github.com/cilium/cilium/pkg/ztunnel/handoff/protocol"
	"github.com/cilium/cilium/pkg/ztunnel/xds"
	"github.com/cilium/cilium/pkg/ztunnel/zds"
)

// Cell serves handoff queries of the local ztunnel pods.
var Cell = cell.Module(
	"ztunnel-handoff",
	"Tells terminating ztunnel pods whether a local replacement is ready",
	cell.Invoke(registerServer),
)

const (
	connDeadline = 2 * time.Second
	// maxTrackedRequesters bounds the memory used to only log answer changes.
	maxTrackedRequesters = 64
)

type params struct {
	cell.In

	Config    config.Config
	Lifecycle cell.Lifecycle
	Logger    *slog.Logger
	DB        *statedb.DB
	ZDS       *zds.Server
	Pods      statedb.Table[k8sTables.LocalPod] `optional:"true"`
}

func registerServer(p params) {
	if !p.Config.EnableZTunnel || p.ZDS == nil {
		return
	}
	p.Lifecycle.Append(newServer(p.Logger, p.DB, p.Pods, p.ZDS.InitialSnapshotSeeded(), protocol.DefaultSocketPath))
}

type server struct {
	logger     *slog.Logger
	db         *statedb.DB
	pods       statedb.Table[k8sTables.LocalPod]
	seeded     <-chan struct{}
	socketPath string

	listener net.Listener
	wg       sync.WaitGroup

	mu      lock.Mutex
	answers map[string]protocol.Answer
}

func newServer(logger *slog.Logger, db *statedb.DB, pods statedb.Table[k8sTables.LocalPod], seeded <-chan struct{}, socketPath string) *server {
	return &server{
		logger:     logger,
		db:         db,
		pods:       pods,
		seeded:     seeded,
		socketPath: socketPath,
		answers:    make(map[string]protocol.Answer),
	}
}

func (s *server) Start(cell.HookContext) error {
	l, err := xds.ListenControlSocket(s.socketPath)
	if err != nil {
		return fmt.Errorf("failed to listen on ztunnel handoff socket: %w", err)
	}
	s.listener = l
	s.wg.Go(s.serve)
	return nil
}

func (s *server) Stop(cell.HookContext) error {
	err := s.listener.Close()
	s.wg.Wait()
	return err
}

func (s *server) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.logger.Warn("Failed to accept ztunnel handoff connection",
				logfields.Socket, s.socketPath,
				logfields.Error, err,
			)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		s.wg.Go(func() { s.handle(conn) })
	}
}

func (s *server) handle(conn net.Conn) {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(connDeadline)); err != nil {
		return
	}
	uid, err := protocol.ReadRequest(conn)
	if err != nil {
		s.logger.Debug("Ignoring invalid ztunnel handoff query", logfields.Error, err)
		return
	}
	answer, pod := s.answer(uid)
	s.logChange(uid, pod, answer)
	if err := protocol.WriteAnswer(conn, answer); err != nil {
		s.logger.Debug("Failed to answer ztunnel handoff query", logfields.Error, err)
	}
}

// answer reports whether a ztunnel pod other than the requester runs on this
// node and is ready. It also returns the requester's pod name, if known.
func (s *server) answer(requester string) (protocol.Answer, string) {
	select {
	case <-s.seeded:
	default:
		return protocol.Unknown, ""
	}
	if s.pods == nil {
		return protocol.Unknown, ""
	}
	txn := s.db.ReadTxn()
	if initialized, _ := s.pods.Initialized(txn); !initialized {
		return protocol.Unknown, ""
	}
	answer, name := protocol.None, ""
	for pod := range s.pods.All(txn) {
		if pod.Pod == nil {
			continue
		}
		if string(pod.UID) == requester {
			name = pod.Name
			continue
		}
		if pod.DeletionTimestamp != nil || !zds.IsZtunnelPod(pod.Pod) ||
			pod.Status.Phase == slim_corev1.PodSucceeded || pod.Status.Phase == slim_corev1.PodFailed {
			continue
		}
		if isReady(pod.Pod) {
			answer = protocol.Ready
		} else if answer == protocol.None {
			answer = protocol.Wait
		}
	}
	return answer, name
}

func isReady(pod *slim_corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == slim_corev1.PodReady {
			return c.Status == slim_corev1.ConditionTrue
		}
	}
	return false
}

// logChange logs an answer when it differs from the previous answer to the
// same requester, so that polling does not flood the log.
func (s *server) logChange(uid, pod string, answer protocol.Answer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if previous, ok := s.answers[uid]; ok && previous == answer {
		return
	}
	if len(s.answers) >= maxTrackedRequesters {
		clear(s.answers)
	}
	s.answers[uid] = answer
	s.logger.Info("Answered ztunnel handoff query",
		logfields.K8sPodName, pod,
		logfields.K8sUID, uid,
		logfields.Result, answer,
	)
}
