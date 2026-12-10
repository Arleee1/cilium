// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

// cilium-ztunnel-handoff runs in ztunnel pods. As an init container, it copies
// itself for later use by the proxy container and waits until the local agent
// serves handoff queries. As the preStop hook of the proxy container, it delays
// the termination signal, and therefore the drain, of the proxy until another
// ztunnel pod on the node is ready to take over the enrolled workloads.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/cilium/cilium/pkg/ztunnel/handoff/protocol"
)

const (
	binaryName = "cilium-ztunnel-handoff"
	podUIDEnv  = "CILIUM_HANDOFF_POD_UID"

	progressInterval = 10 * time.Second
)

type environment struct {
	query  func(ctx context.Context, socket, uid string) (protocol.Answer, error)
	now    func() time.Time
	sleep  func(time.Duration)
	getenv func(string) string
	stderr io.Writer
	log    *logger
}

func main() {
	e := &environment{
		query:  protocol.Query,
		now:    time.Now,
		sleep:  time.Sleep,
		getenv: os.Getenv,
		stderr: os.Stderr,
	}
	e.log = &logger{w: logOutput(), json: os.Getenv("LOG_FORMAT") == "json", now: time.Now}
	os.Exit(run(os.Args[1:], e))
}

// logOutput returns the standard error of the container's main process when
// running as a hook, as kubelet only reports the output of a failed hook.
func logOutput() io.Writer {
	if os.Getpid() != 1 {
		if f, err := os.OpenFile("/proc/1/fd/2", os.O_WRONLY|os.O_APPEND, 0); err == nil {
			return f
		}
	}
	return os.Stderr
}

func run(args []string, e *environment) int {
	if len(args) > 0 {
		switch args[0] {
		case "wait-agent":
			return waitAgent(args[1:], e)
		case "prestop":
			return preStop(args[1:], e)
		}
	}
	fmt.Fprintf(e.stderr, "usage: %s wait-agent|prestop [flags]\n", binaryName)
	return 2
}

type commonFlags struct {
	socket   string
	podUID   string
	interval time.Duration
}

func newFlagSet(name string, e *environment, c *commonFlags) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.StringVar(&c.socket, "socket", protocol.DefaultSocketPath, "Agent socket serving handoff queries")
	fs.StringVar(&c.podUID, "pod-uid", e.getenv(podUIDEnv), "UID of this pod (default $"+podUIDEnv+")")
	fs.DurationVar(&c.interval, "interval", 500*time.Millisecond, "Delay between queries")
	return fs
}

func (c *commonFlags) validate() error {
	if !protocol.ValidUID(c.podUID) {
		return fmt.Errorf("invalid or missing pod UID, set --pod-uid or $%s", podUIDEnv)
	}
	if c.interval <= 0 {
		return errors.New("--interval must be positive")
	}
	return nil
}

// waitAgent returns once the local agent has prepared its initial workload
// snapshot for ztunnel and serves handoff queries. This keeps the proxy from
// connecting to an agent that does not yet support concurrent ztunnel
// connections, or that would make it wait for a snapshot.
func waitAgent(args []string, e *environment) int {
	var c commonFlags
	fs := newFlagSet("wait-agent", e, &c)
	installDir := fs.String("install-dir", "", "Directory to copy this binary to before waiting")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := c.validate(); err != nil {
		e.log.printf("error", "%s", err)
		return 2
	}
	if *installDir != "" {
		if err := install(*installDir); err != nil {
			e.log.printf("error", "failed to install %s: %s", binaryName, err)
			return 1
		}
	}

	start := e.now()
	var p progress
	for {
		answer, err := e.query(context.Background(), c.socket, c.podUID)
		if err == nil && answer != protocol.Unknown {
			e.log.printf("info", "agent serves ztunnel handoff queries after %s", e.now().Sub(start).Round(time.Millisecond))
			return 0
		}
		p.report(e, describe(answer, err), "waiting for the agent to serve ztunnel handoff queries")
		e.sleep(c.interval)
	}
}

// preStop returns once another ztunnel pod on the node is ready, or once the
// agent consistently reports that no other ztunnel pod is bound to the node,
// for example when the DaemonSet is deleted. It fails after the timeout, after
// which kubelet still sends the termination signal.
func preStop(args []string, e *environment) int {
	var c commonFlags
	fs := newFlagSet("prestop", e, &c)
	timeout := fs.Duration("timeout", 90*time.Second, "Maximum time to wait for a ready replacement")
	noneGrace := fs.Duration("none-grace", 10*time.Second,
		"How long the agent must report no other ztunnel pod on the node before stopping without a replacement")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	err := c.validate()
	if err == nil && *timeout <= 0 {
		err = errors.New("--timeout must be positive")
	}
	if err == nil && *noneGrace < 0 {
		err = errors.New("--none-grace must not be negative")
	}
	if err != nil {
		e.log.printf("error", "%s", err)
		fmt.Fprintln(e.stderr, err)
		return 2
	}

	start := e.now()
	deadline := start.Add(*timeout)
	var noneSince time.Time
	var p progress
	for {
		remaining := deadline.Sub(e.now())
		if remaining <= 0 {
			msg := fmt.Sprintf("no ready ztunnel replacement on the node after %s (%s), stopping anyway", *timeout, p.state)
			e.log.printf("warn", "%s", msg)
			fmt.Fprintln(e.stderr, msg)
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), min(remaining, protocol.QueryTimeout))
		answer, err := e.query(ctx, c.socket, c.podUID)
		cancel()
		now := e.now()
		switch {
		case err == nil && answer == protocol.Ready:
			e.log.printf("info", "ztunnel replacement on the node is ready after %s, stopping", now.Sub(start).Round(time.Millisecond))
			return 0
		case err == nil && answer == protocol.None:
			if noneSince.IsZero() {
				noneSince = now
			}
			if now.Sub(noneSince) >= *noneGrace {
				e.log.printf("info", "no other ztunnel pod on the node for %s, stopping without a replacement", now.Sub(noneSince).Round(time.Millisecond))
				return 0
			}
		default:
			noneSince = time.Time{}
		}
		p.report(e, describe(answer, err), "waiting for a ready ztunnel replacement on the node")
		if remaining := deadline.Sub(e.now()); remaining > 0 {
			e.sleep(min(c.interval, remaining))
		}
	}
}

func describe(answer protocol.Answer, err error) string {
	if err != nil {
		return "agent unreachable: " + err.Error()
	}
	return "agent answered " + string(answer)
}

// progress logs a waiting state when it changes and periodically otherwise.
type progress struct {
	state  string
	logged time.Time
}

func (p *progress) report(e *environment, state, msg string) {
	now := e.now()
	if state == p.state && now.Sub(p.logged) < progressInterval {
		return
	}
	p.state, p.logged = state, now
	e.log.printf("info", "%s: %s", msg, state)
}

// install atomically copies the running binary into dir.
func install(dir string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	src, err := os.Open(self)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(dir, "."+binaryName+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, src)
	if err == nil {
		err = tmp.Chmod(0o755)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, binaryName))
}

// logger writes in the plain or JSON format of ztunnel, so that the hook's
// messages fit into the proxy's log.
type logger struct {
	w    io.Writer
	json bool
	now  func() time.Time
}

func (l *logger) printf(level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	ts := l.now().UTC().Format("2006-01-02T15:04:05.000000Z")
	if l.json {
		line, err := json.Marshal(struct {
			Level   string `json:"level"`
			Time    string `json:"time"`
			Scope   string `json:"scope"`
			Message string `json:"message"`
		}{level, ts, binaryName, msg})
		if err == nil {
			fmt.Fprintf(l.w, "%s\n", line)
			return
		}
	}
	fmt.Fprintf(l.w, "%s\t%s\t%s\t%s\n", ts, level, binaryName, msg)
}
