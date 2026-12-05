// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"context"
	"errors"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/constants"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// The cordon is owned by whoever set it. Talos marks the cordons of a client-side
// drain with its own annotation (constants.AnnotationClientCordonedKey), and only
// removes a cordon that carries it: a node somebody else cordoned is left alone, and
// so is a cordon an earlier version of this provider left behind, which has no
// annotation. These tests pin that down, so an upgrade of the Talos library that
// changed it would show.

func drainTestGetNode(ctx context.Context, t *testing.T, cs *fake.Clientset) *corev1.Node {
	t.Helper()

	node, err := cs.CoreV1().Nodes().Get(ctx, drainTestNode, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting node: %v", err)
	}

	return node
}

func drainTestCordonedNode(annotations map[string]string) *corev1.Node {
	node := drainTestNodeObject(corev1.ConditionTrue)
	node.Annotations = annotations
	node.Spec.Unschedulable = true

	return node
}

// TestRunDrained_OwnCordonIsAnnotatedWhileTheActionRuns: the cordon of a node that is
// drained for an upgrade carries the client annotation while the action runs, and is
// removed together with the annotation afterwards.
func TestRunDrained_OwnCordonIsAnnotatedWhileTheActionRuns(t *testing.T) {
	t.Parallel()

	cs := fake.NewSimpleClientset(drainTestNodeObject(corev1.ConditionTrue))

	var during *corev1.Node

	err := talosMachineRunDrained(context.Background(), cs, drainTestNode, drainTestOptions(), func(actionCtx context.Context) error {
		during = drainTestGetNode(actionCtx, t, cs)

		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !during.Spec.Unschedulable {
		t.Error("the node must be cordoned while the action runs")
	}

	if _, ok := during.Annotations[constants.AnnotationClientCordonedKey]; !ok {
		t.Errorf("the cordon must carry %s while the action runs, annotations: %v", constants.AnnotationClientCordonedKey, during.Annotations)
	}

	if _, ok := during.Annotations[constants.AnnotationCordonedKey]; ok {
		t.Errorf("the cordon must not use %s: Talos removes that one by itself while the node runs", constants.AnnotationCordonedKey)
	}

	after := drainTestGetNode(context.Background(), t, cs)

	if after.Spec.Unschedulable {
		t.Error("the node must be uncordoned after the action")
	}

	if _, ok := after.Annotations[constants.AnnotationClientCordonedKey]; ok {
		t.Errorf("the annotation must be removed with the cordon, annotations: %v", after.Annotations)
	}
}

// TestRunDrained_FailedActionRemovesTheCordonAndItsAnnotation: a failed action still
// gives the node back, with nothing of ours left on it.
func TestRunDrained_FailedActionRemovesTheCordonAndItsAnnotation(t *testing.T) {
	t.Parallel()

	cs := fake.NewSimpleClientset(drainTestNodeObject(corev1.ConditionTrue))
	actionErr := errors.New("reboot failed")

	err := talosMachineRunDrained(context.Background(), cs, drainTestNode, drainTestOptions(), func(context.Context) error {
		return actionErr
	})
	if !errors.Is(err, actionErr) {
		t.Fatalf("expected the action error, got: %v", err)
	}

	after := drainTestGetNode(context.Background(), t, cs)

	if after.Spec.Unschedulable {
		t.Error("the node must be uncordoned after a failed action")
	}

	if _, ok := after.Annotations[constants.AnnotationClientCordonedKey]; ok {
		t.Errorf("the annotation must be removed with the cordon, annotations: %v", after.Annotations)
	}
}

// TestRunDrained_ACordonThatIsNotOursIsLeftInPlace: a node that was already cordoned
// when the upgrade starts is still drained and upgraded, but it is not ours to
// uncordon afterwards. That covers an operator's cordon, Talos's own, and the cordon
// an earlier version of this provider left on a node that did not come back Ready: it
// has no annotation, so it needs a `kubectl uncordon`.
func TestRunDrained_ACordonThatIsNotOursIsLeftInPlace(t *testing.T) {
	t.Parallel()

	for name, annotations := range map[string]map[string]string{
		"cordoned by an operator, or by an earlier provider version": nil,
		"cordoned by Talos": {constants.AnnotationCordonedKey: ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cs := fake.NewSimpleClientset(drainTestCordonedNode(annotations))
			ran := false

			err := talosMachineRunDrained(context.Background(), cs, drainTestNode, drainTestOptions(), func(context.Context) error {
				ran = true

				return nil
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !ran {
				t.Error("the action must still run on a node that was already cordoned")
			}

			after := drainTestGetNode(context.Background(), t, cs)

			if !after.Spec.Unschedulable {
				t.Error("a cordon that is not ours must stay in place")
			}

			if _, ok := after.Annotations[constants.AnnotationClientCordonedKey]; ok {
				t.Errorf("the node was not cordoned by us, so it must not get %s, annotations: %v", constants.AnnotationClientCordonedKey, after.Annotations)
			}

			for key := range annotations {
				if _, ok := after.Annotations[key]; !ok {
					t.Errorf("the annotation %s of the other owner must be kept, annotations: %v", key, after.Annotations)
				}
			}
		})
	}
}
