// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package protocol

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReadRequest(t *testing.T) {
	uid := "0b6c3f5e-7a2d-4f6e-9d1a-2c3b4d5e6f70"
	for _, tc := range []struct {
		name  string
		input string
		valid bool
	}{
		{"uid", uid + "\n", true},
		{"missing newline", uid, false},
		{"empty", "\n", false},
		{"path characters", "../" + uid + "\n", false},
		{"overlong", strings.Repeat("a", maxUIDLength+1) + "\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadRequest(strings.NewReader(tc.input))
			if !tc.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, uid, got)
		})
	}
}

func TestQuery(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "handoff.sock")
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })

	replies := make(chan string, 1)
	requests := make(chan string, 1)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			uid, err := ReadRequest(conn)
			if err == nil {
				requests <- uid
				conn.Write([]byte(<-replies))
			}
			conn.Close()
		}
	}()

	uid := "0b6c3f5e-7a2d-4f6e-9d1a-2c3b4d5e6f70"
	replies <- "ready\n"
	answer, err := Query(context.Background(), socket, uid)
	require.NoError(t, err)
	require.Equal(t, Ready, answer)
	require.Equal(t, uid, <-requests)

	replies <- "maybe\n"
	_, err = Query(context.Background(), socket, uid)
	require.ErrorContains(t, err, "invalid handoff answer")
	<-requests

	// An agent that accepts but never answers must not block the caller
	// beyond its deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = Query(ctx, socket, uid)
	require.Error(t, err)
	require.Less(t, time.Since(start), QueryTimeout)
	<-requests
	replies <- "none\n"

	_, err = Query(context.Background(), filepath.Join(t.TempDir(), "missing.sock"), uid)
	require.Error(t, err)
}
