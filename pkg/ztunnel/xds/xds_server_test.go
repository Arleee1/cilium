// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package xds

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDispatchToOverlappingStreams(t *testing.T) {
	s := newServer(slog.New(slog.DiscardHandler), nil, nil, nil, nil, 1, nil)
	old, replacement := make(chan *EndpointEvent, 1), make(chan *EndpointEvent, 2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.subscribers[old], s.subscribers[replacement] = cancel, func() { t.Error("replacement disconnected") }
	s.wg.Go(s.dispatch)
	defer func() { close(s.stop); s.wg.Wait() }()
	for _, typ := range []EndpointEventType{CREATE, REMOVED} {
		event := &EndpointEvent{Type: typ}
		s.endpointEventChan <- event
		select {
		case got := <-replacement:
			require.Same(t, event, got)
		case <-time.After(time.Second):
			t.Fatal("replacement missed namespace event")
		}
	}
	require.Equal(t, CREATE, (<-old).Type)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("stalled stream was not forced to resync")
	}
}

func TestControlSocket(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "control")
	path := filepath.Join(dir, "grpc.sock")
	l, err := ListenControlSocket(path)
	require.NoError(t, err)
	for p, want := range map[string]os.FileMode{dir: 0o700, path: 0o600} {
		info, err := os.Stat(p)
		require.NoError(t, err)
		require.Equal(t, want, info.Mode().Perm())
	}
	require.NoError(t, l.Close())
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0o600))
	_, err = ListenControlSocket(path)
	require.Error(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}
