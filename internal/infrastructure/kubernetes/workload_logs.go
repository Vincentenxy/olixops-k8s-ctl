package kubernetes

import (
	"context"

	"olixops-k8s-ctl/internal/domain/fault"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/pager"
)

type WorkloadLogPod struct {
	Name       string
	UID        string
	Containers []string
}

// WorkloadLogPods uses selectors to narrow the search and controller UIDs to prove ownership.
func (c *Client) WorkloadLogPods(ctx context.Context, namespace, kind, name, expectedUID string) ([]WorkloadLogPod, error) {
	uid, selector, err := c.workloadIdentity(ctx, namespace, kind, name)
	if err != nil {
		return nil, err
	}
	// Use the same controller lookup for the precondition and for Pod ownership.
	if expectedUID != "" && string(uid) != expectedUID {
		return nil, fault.Conflict("workload identity changed")
	}
	if uid == "" || selector == nil || len(selector.MatchLabels)+len(selector.MatchExpressions) == 0 {
		return nil, fault.Conflict("workload has no UID or Pod selector")
	}
	labels, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return nil, fault.Conflict("workload has an invalid Pod selector")
	}
	options := metav1.ListOptions{LabelSelector: labels.String()}
	ownerKind := kind
	owners := map[types.UID]struct{}{uid: {}}
	if kind == "Deployment" {
		ownerKind = "ReplicaSet"
		owners = make(map[types.UID]struct{})
		replicaSets := c.core.AppsV1().ReplicaSets(namespace)
		replicaSetPages := pager.New(func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			return replicaSets.List(ctx, options)
		})
		err := replicaSetPages.EachListItem(ctx, options, func(item runtime.Object) error {
			rs := item.(*appsv1.ReplicaSet)
			owner := metav1.GetControllerOfNoCopy(rs)
			if rs.UID != "" && owner != nil && owner.Kind == "Deployment" && owner.UID == uid {
				owners[rs.UID] = struct{}{}
			}
			return nil
		})
		if err != nil || len(owners) == 0 {
			return nil, err
		}
	}

	var result []WorkloadLogPod
	pods := c.core.CoreV1().Pods(namespace)
	podPages := pager.New(func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
		return pods.List(ctx, options)
	})
	err = podPages.EachListItem(ctx, options, func(item runtime.Object) error {
		pod := item.(*corev1.Pod)
		owner := metav1.GetControllerOfNoCopy(pod)
		if pod.UID == "" || owner == nil || owner.Kind != ownerKind {
			return nil
		}
		if _, owned := owners[owner.UID]; !owned {
			return nil
		}
		target := WorkloadLogPod{Name: pod.Name, UID: string(pod.UID), Containers: make([]string, 0, len(pod.Spec.Containers))}
		for _, container := range pod.Spec.Containers {
			target.Containers = append(target.Containers, container.Name)
		}
		result = append(result, target)
		return nil
	})
	return result, err
}
