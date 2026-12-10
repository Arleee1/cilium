// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cilium/cilium/pkg/ztunnel/handoff/protocol"
)

const testUID = "0b6c3f5e-7a2d-4f6e-9d1a-2c3b4d5e6f70"

type reply struct {
	answer protocol.Answer
	err    error
}

// fakeEnvironment answers queries from replies, repeating the last one, and
// advances a fake clock by latency per query and by the requested sleeps.
func fakeEnvironment(t *testing.T, latency time.Duration, replies ...reply) (*environment, *time.Time, *int) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	queries := 0
	var stderr, log bytes.Buffer
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("log:\n%sstderr:\n%s", log.String(), stderr.String())
		}
	})
	e := &environment{
		query: func(ctx context.Context, socket, uid string) (protocol.Answer, error) {
			require.Equal(t, protocol.DefaultSocketPath, socket)
			require.Equal(t, testUID, uid)
			deadline, ok := ctx.Deadline()
			if ok {
				require.LessOrEqual(t, time.Until(deadline), protocol.QueryTimeout)
			}
			r := replies[min(queries, len(replies)-1)]
			queries++
			now = now.Add(latency)
			return r.answer, r.err
		},
		now:    func() time.Time { return now },
		sleep:  func(d time.Duration) { now = now.Add(d) },
		getenv: func(string) string { return testUID },
		stderr: &stderr,
	}
	e.log = &logger{w: &log, now: e.now}
	return e, &start, &queries
}

var unreachable = reply{err: errors.New("connect: no such file or directory")}

func TestPreStop(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		replies []reply
		code    int
		elapsed time.Duration
	}{
		{
			name:    "replacement ready after agent restart",
			replies: []reply{{answer: protocol.Wait}, unreachable, unreachable, {answer: protocol.Unknown}, {answer: protocol.Wait}, {answer: protocol.Ready}},
			code:    0,
			elapsed: 5 * 500 * time.Millisecond,
		},
		{
			name:    "no replacement is scheduled",
			replies: []reply{{answer: protocol.None}},
			code:    0,
			elapsed: 10 * time.Second,
		},
		{
			name: "none must be stable for the grace period",
			// The surge pod appears after 3s and the agent restarts after 4s.
			replies: []reply{
				{answer: protocol.None}, {answer: protocol.None}, {answer: protocol.None}, {answer: protocol.None}, {answer: protocol.None}, {answer: protocol.None},
				{answer: protocol.Wait}, {answer: protocol.Wait}, unreachable, {answer: protocol.None},
			},
			code:    0,
			elapsed: 9*500*time.Millisecond + 10*time.Second,
		},
		{
			name:    "timeout without a ready replacement",
			args:    []string{"--timeout=7s", "--none-grace=20s"},
			replies: []reply{{answer: protocol.Wait}, {answer: protocol.None}},
			code:    1,
			elapsed: 7 * time.Second,
		},
		{
			name:    "timeout while the agent is unreachable",
			args:    []string{"--timeout=3s"},
			replies: []reply{unreachable},
			code:    1,
			elapsed: 3 * time.Second,
		},
		{
			name: "invalid arguments",
			args: []string{"--interval=0s"},
			code: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, start, queries := fakeEnvironment(t, 0, tc.replies...)
			require.Equal(t, tc.code, run(append([]string{"prestop"}, tc.args...), e))
			require.Equal(t, tc.elapsed, e.now().Sub(*start))
			if tc.code == 2 {
				require.Zero(t, *queries)
			}
		})
	}
}

func TestPreStopDoesNotOvershootTimeout(t *testing.T) {
	// Each query takes most of the remaining time.
	e, start, _ := fakeEnvironment(t, 1900*time.Millisecond, reply{answer: protocol.Wait})
	require.Equal(t, 1, run([]string{"prestop", "--timeout=5s", "--interval=1s"}, e))
	require.LessOrEqual(t, e.now().Sub(*start), 5*time.Second+1900*time.Millisecond)
	require.GreaterOrEqual(t, e.now().Sub(*start), 5*time.Second)
}

func TestPreStopRequiresPodUID(t *testing.T) {
	e, _, queries := fakeEnvironment(t, 0, reply{answer: protocol.Ready})
	e.getenv = func(string) string { return "" }
	require.Equal(t, 2, run([]string{"prestop"}, e))
	require.Zero(t, *queries)
}

func TestWaitAgent(t *testing.T) {
	e, start, queries := fakeEnvironment(t, 0, unreachable, unreachable, reply{answer: protocol.Unknown}, reply{answer: protocol.None})
	dir := t.TempDir()
	require.Equal(t, 0, run([]string{"wait-agent", "--install-dir", dir}, e))
	require.Equal(t, 4, *queries)
	require.Equal(t, 3*500*time.Millisecond, e.now().Sub(*start))

	self, err := os.Executable()
	require.NoError(t, err)
	want, err := os.ReadFile(self)
	require.NoError(t, err)
	installed := filepath.Join(dir, binaryName)
	got, err := os.ReadFile(installed)
	require.NoError(t, err)
	require.Equal(t, want, got)
	fi, err := os.Stat(installed)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), fi.Mode().Perm())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestLoggerFormats(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 6000, time.FixedZone("x", 3600)) }
	var plain, structured bytes.Buffer
	(&logger{w: &plain, now: now}).printf("info", "waiting: %s", "agent answered wait")
	(&logger{w: &structured, json: true, now: now}).printf("warn", "stopping")

	require.Equal(t, "2026-01-02T02:04:05.000006Z\tinfo\tcilium-ztunnel-handoff\twaiting: agent answered wait\n", plain.String())
	var line map[string]string
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(structured.Bytes()), &line))
	require.Equal(t, map[string]string{
		"level": "warn", "time": "2026-01-02T02:04:05.000006Z", "scope": "cilium-ztunnel-handoff", "message": "stopping",
	}, line)
	require.True(t, strings.HasSuffix(structured.String(), "\n"))
}
