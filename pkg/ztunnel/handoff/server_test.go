// This file was not reviewed by a human before submission
// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package handoff

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cilium/hive/hivetest"
	"github.com/cilium/statedb"
	"github.com/stretchr/testify/require"
	apimachineryTypes "k8s.io/apimachinery/pkg/types"

	slim_corev1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/api/core/v1"
	slim_metav1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/apis/meta/v1"
	k8sTables "github.com/cilium/cilium/pkg/k8s/tables"
	"github.com/cilium/cilium/pkg/option"
	"github.com/cilium/cilium/pkg/ztunnel/handoff/protocol"
)

const requester = "0b6c3f5e-7a2d-4f6e-9d1a-2c3b4d5e6f70"

func ztunnelPod(name, uid string, ready bool, mutate ...func(*slim_corev1.Pod)) *slim_corev1.Pod {
	controller := true
	status := slim_corev1.ConditionFalse
	if ready {
		status = slim_corev1.ConditionTrue
	}
	pod := &slim_corev1.Pod{
		ObjectMeta: slim_metav1.ObjectMeta{
			Namespace: "kube-system", Name: name, UID: apimachineryTypes.UID(uid),
			Labels: map[string]string{"app": "ztunnel-cilium"},
			OwnerReferences: []slim_metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: "ztunnel-cilium", Controller: &controller,
			}},
		},
		Status: slim_corev1.PodStatus{
			Phase:      slim_corev1.PodRunning,
			Conditions: []slim_corev1.PodCondition{{Type: slim_corev1.PodReady, Status: status}},
		},
	}
	for _, m := range mutate {
		m(pod)
	}
	return pod
}

func TestAnswer(t *testing.T) {
	previous := option.Config.K8sNamespace
	option.Config.K8sNamespace = "kube-system"
	t.Cleanup(func() { option.Config.K8sNamespace = previous })

	self := ztunnelPod("ztunnel-cilium-old", requester, true)
	terminating := func(p *slim_corev1.Pod) { p.DeletionTimestamp = &slim_metav1.Time{} }
	failed := func(p *slim_corev1.Pod) { p.Status.Phase = slim_corev1.PodFailed }
	unowned := func(p *slim_corev1.Pod) { p.OwnerReferences = nil }
	otherNamespace := func(p *slim_corev1.Pod) { p.Namespace = "default" }

	for _, tc := range []struct {
		name        string
		seeded      bool
		initialized bool
		pods        []*slim_corev1.Pod
		want        protocol.Answer
	}{
		{"not seeded", false, true, []*slim_corev1.Pod{self, ztunnelPod("new", "uid-new", true)}, protocol.Unknown},
		{"pods not listed", true, false, []*slim_corev1.Pod{self, ztunnelPod("new", "uid-new", true)}, protocol.Unknown},
		{"only self", true, true, []*slim_corev1.Pod{self}, protocol.None},
		{"replacement not ready", true, true, []*slim_corev1.Pod{self, ztunnelPod("new", "uid-new", false)}, protocol.Wait},
		{"replacement ready", true, true, []*slim_corev1.Pod{self, ztunnelPod("new", "uid-new", true)}, protocol.Ready},
		{"one of two ready", true, true, []*slim_corev1.Pod{self, ztunnelPod("a", "uid-a", false), ztunnelPod("b", "uid-b", true)}, protocol.Ready},
		{"ready pod terminating", true, true, []*slim_corev1.Pod{self, ztunnelPod("new", "uid-new", true, terminating)}, protocol.None},
		{"ready pod failed", true, true, []*slim_corev1.Pod{self, ztunnelPod("new", "uid-new", true, failed)}, protocol.None},
		{"ready pod not owned by the DaemonSet", true, true, []*slim_corev1.Pod{self, ztunnelPod("new", "uid-new", true, unowned)}, protocol.None},
		{"ready pod in another namespace", true, true, []*slim_corev1.Pod{self, ztunnelPod("new", "uid-new", true, otherNamespace)}, protocol.None},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := statedb.New()
			pods, err := k8sTables.NewPodTable(db)
			require.NoError(t, err)
			wtxn := db.WriteTxn(pods)
			complete := pods.RegisterInitializer(wtxn, "test")
			for _, pod := range tc.pods {
				_, _, err := pods.Insert(wtxn, k8sTables.LocalPod{Pod: pod})
				require.NoError(t, err)
			}
			wtxn.Commit()
			if tc.initialized {
				wtxn = db.WriteTxn(pods)
				complete(wtxn)
				wtxn.Commit()
			}
			seeded := make(chan struct{})
			if tc.seeded {
				close(seeded)
			}

			s := newServer(hivetest.Logger(t), db, pods, seeded, "")
			answer, name := s.answer(requester)
			require.Equal(t, tc.want, answer)
			if tc.seeded && tc.initialized {
				require.Equal(t, self.Name, name)
			}
		})
	}
}

func TestServe(t *testing.T) {
	previous := option.Config.K8sNamespace
	option.Config.K8sNamespace = "kube-system"
	t.Cleanup(func() { option.Config.K8sNamespace = previous })

	db := statedb.New()
	pods, err := k8sTables.NewPodTable(db)
	require.NoError(t, err)
	wtxn := db.WriteTxn(pods)
	pods.RegisterInitializer(wtxn, "test")(wtxn)
	for _, pod := range []*slim_corev1.Pod{ztunnelPod("old", requester, true), ztunnelPod("new", "uid-new", false)} {
		_, _, err := pods.Insert(wtxn, k8sTables.LocalPod{Pod: pod})
		require.NoError(t, err)
	}
	wtxn.Commit()
	seeded := make(chan struct{})
	close(seeded)

	socket := filepath.Join(t.TempDir(), "control", "handoff.sock")
	s := newServer(hivetest.Logger(t), db, pods, seeded, socket)
	require.NoError(t, s.Start(context.Background()))

	answer, err := protocol.Query(context.Background(), socket, requester)
	require.NoError(t, err)
	require.Equal(t, protocol.Wait, answer)

	wtxn = db.WriteTxn(pods)
	_, _, err = pods.Insert(wtxn, k8sTables.LocalPod{Pod: ztunnelPod("new", "uid-new", true)})
	require.NoError(t, err)
	wtxn.Commit()
	answer, err = protocol.Query(context.Background(), socket, requester)
	require.NoError(t, err)
	require.Equal(t, protocol.Ready, answer)

	fi, err := os.Stat(socket)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	require.NoError(t, s.Stop(context.Background()))
	_, err = protocol.Query(context.Background(), socket, requester)
	require.Error(t, err)
}
