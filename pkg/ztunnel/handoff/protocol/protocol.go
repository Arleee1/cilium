// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

// Package protocol implements the line protocol a ztunnel pod uses to ask the
// local Cilium agent whether another ztunnel pod on the node can take over its
// traffic. It only depends on the standard library and its pkg/time wrapper so
// that the helper binary copied into ztunnel pods stays small.
package protocol

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/cilium/cilium/pkg/time"
)

// DefaultSocketPath is where the agent serves handoff queries, next to the
// ztunnel control socket in the same agent-owned directory.
const DefaultSocketPath = "/var/run/cilium/ztunnel-control/handoff.sock"

// QueryTimeout bounds a single query, including the connection attempt.
const QueryTimeout = 2 * time.Second

// Answer describes the other ztunnel pods on the node of the querying pod.
type Answer string

const (
	// Unknown means the agent cannot answer yet because it has not prepared
	// its initial workload snapshot or has not listed the local pods.
	Unknown Answer = "unknown"
	// Ready means another ztunnel pod on the node is ready.
	Ready Answer = "ready"
	// Wait means another ztunnel pod on the node exists but is not ready.
	Wait Answer = "wait"
	// None means no other ztunnel pod is bound to the node.
	None Answer = "none"
)

const (
	maxUIDLength    = 64
	maxAnswerLength = 16
)

// ValidUID reports whether uid has the shape of a Kubernetes object UID.
func ValidUID(uid string) bool {
	if uid == "" || len(uid) > maxUIDLength {
		return false
	}
	for _, c := range uid {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '-':
		default:
			return false
		}
	}
	return true
}

// ParseAnswer validates an answer received from the agent.
func ParseAnswer(s string) (Answer, error) {
	switch a := Answer(s); a {
	case Unknown, Ready, Wait, None:
		return a, nil
	}
	return "", fmt.Errorf("invalid handoff answer %q", s)
}

// ReadRequest reads the UID of the querying pod.
func ReadRequest(r io.Reader) (string, error) {
	uid, err := readLine(r, maxUIDLength)
	if err != nil {
		return "", err
	}
	if !ValidUID(uid) {
		return "", fmt.Errorf("invalid pod UID %q", uid)
	}
	return uid, nil
}

// WriteAnswer writes the agent's answer.
func WriteAnswer(w io.Writer, a Answer) error {
	if _, err := ParseAnswer(string(a)); err != nil {
		return err
	}
	_, err := io.WriteString(w, string(a)+"\n")
	return err
}

// Query asks the agent serving socket about the ztunnel pods that could take
// over from the pod with the given UID.
func Query(ctx context.Context, socket, uid string) (Answer, error) {
	if !ValidUID(uid) {
		return "", fmt.Errorf("invalid pod UID %q", uid)
	}
	ctx, cancel := context.WithTimeout(ctx, QueryTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return "", err
		}
	}
	if _, err := io.WriteString(conn, uid+"\n"); err != nil {
		return "", err
	}
	line, err := readLine(conn, maxAnswerLength)
	if err != nil {
		return "", err
	}
	return ParseAnswer(line)
}

// readLine reads one newline-terminated line of at most limit bytes.
func readLine(r io.Reader, limit int) (string, error) {
	line, err := bufio.NewReaderSize(io.LimitReader(r, int64(limit)+1), 64).ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			return "", errors.New("missing or overlong line")
		}
		return "", err
	}
	return strings.TrimSuffix(line, "\n"), nil
}
