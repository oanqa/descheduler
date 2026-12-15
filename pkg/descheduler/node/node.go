/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	clientset "k8s.io/client-go/kubernetes"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"sigs.k8s.io/descheduler/pkg/api"
	podutil "sigs.k8s.io/descheduler/pkg/descheduler/pod"
	"sigs.k8s.io/descheduler/pkg/utils"
)

const workersCount = 100

// ReadyNodes returns ready nodes irrespective of whether they are
// schedulable or not.
func ReadyNodes(ctx context.Context, client clientset.Interface, nodeLister listersv1.NodeLister, nodeSelector string) ([]*v1.Node, error) {
	ns, err := labels.Parse(nodeSelector)
	if err != nil {
		return []*v1.Node{}, err
	}

	var nodes []*v1.Node
	// err is defined above
	if nodes, err = nodeLister.List(ns); err != nil {
		return []*v1.Node{}, err
	}

	if len(nodes) == 0 {
		klog.V(2).InfoS("Node lister returned empty list, now fetch directly")

		nItems, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: nodeSelector})
		if err != nil {
			return []*v1.Node{}, err
		}

		if nItems == nil || len(nItems.Items) == 0 {
			return []*v1.Node{}, nil
		}

		for i := range nItems.Items {
			node := nItems.Items[i]
			nodes = append(nodes, &node)
		}
	}

	readyNodes := make([]*v1.Node, 0, len(nodes))
	for _, node := range nodes {
		if IsReady(node) {
			readyNodes = append(readyNodes, node)
		}
	}
	return readyNodes, nil
}

// ReadyNodesFromInterfaces converts a list of interface{} items to ready nodes.
// Each interface{} item is expected to be a *v1.Node. Only ready nodes are returned.
func ReadyNodesFromInterfaces(nodeInterfaces []interface{}) ([]*v1.Node, error) {
	readyNodes := make([]*v1.Node, 0, len(nodeInterfaces))
	for i, nodeInterface := range nodeInterfaces {
		node, ok := nodeInterface.(*v1.Node)
		if !ok {
			return nil, fmt.Errorf("item at index %d is not a *v1.Node", i)
		}
		if IsReady(node) {
			readyNodes = append(readyNodes, node)
		}
	}
	return readyNodes, nil
}

// IsReady checks if the descheduler could run against given node.
func IsReady(node *v1.Node) bool {
	for i := range node.Status.Conditions {
		cond := &node.Status.Conditions[i]
		// We consider the node for scheduling only when its:
		// - NodeReady condition status is ConditionTrue,
		// - NodeOutOfDisk condition status is ConditionFalse,
		// - NodeNetworkUnavailable condition status is ConditionFalse.
		if cond.Type == v1.NodeReady && cond.Status != v1.ConditionTrue {
			klog.V(1).InfoS("Ignoring node", "node", klog.KObj(node), "condition", cond.Type, "status", cond.Status)
			return false
		} /*else if cond.Type == v1.NodeOutOfDisk && cond.Status != v1.ConditionFalse {
			klog.V(4).InfoS("Ignoring node with condition status", "node", klog.KObj(node.Name), "condition", cond.Type, "status", cond.Status)
			return false
		} else if cond.Type == v1.NodeNetworkUnavailable && cond.Status != v1.ConditionFalse {
			klog.V(4).InfoS("Ignoring node with condition status", "node", klog.KObj(node.Name), "condition", cond.Type, "status", cond.Status)
			return false
		}*/
	}
	// Ignore nodes that are marked unschedulable
	/*if node.Spec.Unschedulable {
		klog.V(4).InfoS("Ignoring node since it is unschedulable", "node", klog.KObj(node.Name))
		return false
	}*/
	return true
}

// NodeFit returns nil if the provided pod can be scheduled onto the provided node.
// Otherwise, it returns an error explaining why the node does not fit the pod.
//
// This function is used when the NodeFit pod filtering feature of the Descheduler is enabled.
// It considers a subset of the Kubernetes Scheduler's predicates
// when deciding if a pod would fit on a node. More predicates may be added in the future.
//
// The checks are ordered from fastest to slowest to reduce unnecessary computation,
// especially for nodes that are clearly unsuitable early in the evaluation process.
func NodeFit(ctx context.Context, nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, node *v1.Node) error {
	return nodeFit(ctx, nodeIndexer, pod, node, nil)
}

// nodeFit is the implementation backing NodeFit. It additionally accounts for the resource
// requests of extraPods, which are treated as if they were already assigned to the node.
func nodeFit(ctx context.Context, nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, node *v1.Node, extraPods []*v1.Pod) error {
	// Check if the node is marked as unschedulable.
	if IsNodeUnschedulable(node) {
		return errors.New("node is not schedulable")
	}

	// Check if the pod matches the node's label selector (nodeSelector) and required node affinity rules.
	if ok, err := utils.PodMatchNodeSelector(pod, node); err != nil {
		return err
	} else if !ok {
		return errors.New("pod node selector does not match the node label")
	}

	// Check taints on the node that have effect NoSchedule or NoExecute.
	ok := utils.TolerationsTolerateTaintsWithFilter(ctx, pod.Spec.Tolerations, node.Spec.Taints, func(taint *v1.Taint) bool {
		return taint.Effect == v1.TaintEffectNoSchedule || taint.Effect == v1.TaintEffectNoExecute
	})
	if !ok {
		return errors.New("pod does not tolerate taints on the node")
	}

	// Check if the pod violates any inter-pod anti-affinity rules with existing pods on the node.
	// This involves iterating over all pods assigned to the node and evaluating label selectors.
	if match, err := podMatchesInterPodAntiAffinity(nodeIndexer, pod, node); err != nil {
		return err
	} else if match {
		return errors.New("pod matches inter-pod anti-affinity rule of other pod on node")
	}

	// Check whether the node has enough available resources to accommodate the pod.
	if pod.Spec.NodeName == "" || pod.Spec.NodeName != node.Name {
		if ok, reqError := fitsRequestWithPods(nodeIndexer, pod, node, extraPods); !ok {
			return reqError
		}
	}

	return nil
}

func podFitsNodes(nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, nodes []*v1.Node, excludeFilter func(pod *v1.Pod, node *v1.Node) bool) bool {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var filteredLen int32
	checkNode := func(i int) {
		node := nodes[i]
		if excludeFilter != nil && excludeFilter(pod, node) {
			return
		}
		err := NodeFit(ctx, nodeIndexer, pod, node)
		if err == nil {
			klog.V(4).InfoS("Pod fits on node", "pod", klog.KObj(pod), "node", klog.KObj(node))
			atomic.AddInt32(&filteredLen, 1)
			cancel()
		} else {
			klog.V(4).InfoS("Pod does not fit on node", "pod", klog.KObj(pod), "node", klog.KObj(node), "err", err.Error())
		}
	}

	// Stops searching for more nodes once a node are found.
	workqueue.ParallelizeUntil(ctx, workersCount, len(nodes), checkNode)

	return filteredLen > 0
}

// PodFitsAnyOtherNode checks if the given pod will fit any of the given nodes, besides the node
// the pod is already running on. The predicates used to determine if the pod will fit can be found in the NodeFit function.
func PodFitsAnyOtherNode(nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, nodes []*v1.Node) bool {
	return podFitsNodes(nodeIndexer, pod, nodes, func(pod *v1.Pod, node *v1.Node) bool {
		return pod.Spec.NodeName == node.Name
	})
}

// PodFitsAnyOtherNodeExceptKarpenter checks if the given pod will fit any of the given nodes,
// besides the node the pod is already running on and nodes managed by Karpenter. The predicates
// used to determine if the pod will fit can be found in the NodeFit function.
func PodFitsAnyOtherNodeExceptKarpenter(nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, nodes []*v1.Node) bool {
	return podFitsNodes(nodeIndexer, pod, nodes, func(pod *v1.Pod, node *v1.Node) bool {
		if pod.Spec.NodeName == node.Name {
			return true
		}

		if _, ok := node.Labels["karpenter.sh/registered"]; ok {
			return true
		}

		return false
	})
}

// PodFitResult describes the outcome of searching for a node that can accommodate a pod.
type PodFitResult struct {
	// Node is the node the pod fits on, if any. It is nil when no candidate node fits.
	Node *v1.Node
	// ResourceLimited is true when the pod was rejected from every non-Karpenter candidate
	// node solely because of insufficient resources. In this case the remaining cluster
	// capacity cannot absorb another eviction and the pod should not be evicted.
	ResourceLimited bool
	// KarpenterOnly is true when there were no non-Karpenter candidate nodes but at least one
	// Karpenter-managed candidate node. The pod should not be evicted in this case, as it would
	// only be rescheduled onto a Karpenter-managed node.
	KarpenterOnly bool
}

// PodFitsAnyOtherNodeExceptKarpenterAccounting checks if the given pod will fit any of the given
// nodes, besides the node the pod is already running on and nodes managed by Karpenter. Unlike
// PodFitsAnyOtherNodeExceptKarpenter, the resource requests of the pods in pendingPods are
// subtracted from each candidate node, so pods that have already been selected for eviction and
// tentatively placed there are taken into account. This prevents evicting more pods than the
// remaining cluster capacity can absorb. See PodFitResult for the outcome.
func PodFitsAnyOtherNodeExceptKarpenterAccounting(nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, nodes []*v1.Node, pendingPods map[string][]*v1.Pod) PodFitResult {
	ctx := context.Background()

	var nonKarpenterCandidates, karpenterCandidates int
	resourceLimited := true

	for _, node := range nodes {
		if pod.Spec.NodeName == node.Name {
			continue
		}

		if _, ok := node.Labels["karpenter.sh/registered"]; ok {
			karpenterCandidates++
			continue
		}
		nonKarpenterCandidates++

		err := nodeFit(ctx, nodeIndexer, pod, node, pendingPods[node.Name])
		if err == nil {
			klog.V(4).InfoS("Pod fits on node", "pod", klog.KObj(pod), "node", klog.KObj(node))
			return PodFitResult{Node: node}
		}
		klog.V(4).InfoS("Pod does not fit on node", "pod", klog.KObj(pod), "node", klog.KObj(node), "err", err.Error())

		if !isInsufficientResourceError(err) {
			resourceLimited = false
		}
	}

	if nonKarpenterCandidates > 0 && resourceLimited {
		return PodFitResult{ResourceLimited: true}
	}

	if nonKarpenterCandidates == 0 && karpenterCandidates > 0 {
		return PodFitResult{KarpenterOnly: true}
	}

	return PodFitResult{}
}

// isInsufficientResourceError reports whether the given error returned by NodeFit indicates that
// the node was rejected because it lacks the resources requested by the pod.
func isInsufficientResourceError(err error) bool {
	return strings.HasPrefix(err.Error(), "insufficient ")
}

// PodFitsAnyNode checks if the given pod will fit any of the given nodes. The predicates used
// to determine if the pod will fit can be found in the NodeFit function.
func PodFitsAnyNode(nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, nodes []*v1.Node) bool {
	return podFitsNodes(nodeIndexer, pod, nodes, nil)
}

// PodFitsCurrentNode checks if the given pod will fit onto the given node. The predicates used
// to determine if the pod will fit can be found in the NodeFit function.
func PodFitsCurrentNode(ctx context.Context, nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, node *v1.Node) bool {
	err := NodeFit(ctx, nodeIndexer, pod, node)
	if err == nil {
		klog.V(4).InfoS("Pod fits on node", "pod", klog.KObj(pod), "node", klog.KObj(node))
		return true
	}

	klog.V(4).InfoS("Pod does not fit on current node",
		"pod", klog.KObj(pod), "node", klog.KObj(node), "error", err)

	return false
}

// IsNodeUnschedulable checks if the node is unschedulable. This is a helper function to check only in case of
// underutilized node so that they won't be accounted for.
func IsNodeUnschedulable(node *v1.Node) bool {
	return node.Spec.Unschedulable
}

// fitsRequest determines if a pod can fit on a node based on its resource requests. It returns true if
// the pod will fit.
func fitsRequest(nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, node *v1.Node) (bool, error) {
	return fitsRequestWithPods(nodeIndexer, pod, node, nil)
}

// fitsRequestWithPods determines if a pod can fit on a node based on its resource requests. It
// additionally accounts for the resource requests of extraPods, which are treated as if they
// were already assigned to the node. It returns true if the pod will fit.
func fitsRequestWithPods(nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, node *v1.Node, extraPods []*v1.Pod) (bool, error) {
	// Get pod requests
	podRequests, _ := utils.PodRequestsAndLimits(pod)
	resourceNames := []v1.ResourceName{v1.ResourcePods}
	for name := range podRequests {
		resourceNames = append(resourceNames, name)
	}

	availableResources, err := nodeAvailableResourcesWithPods(nodeIndexer, node, resourceNames, extraPods,
		func(pod *v1.Pod) (v1.ResourceList, error) {
			req, _ := utils.PodRequestsAndLimits(pod)
			return req, nil
		},
	)
	if err != nil {
		return false, err
	}

	for _, resource := range resourceNames {
		if resource == v1.ResourcePods {
			continue
		}
		podResourceRequest, requested := podRequests[resource]
		if !requested || podResourceRequest.IsZero() {
			// The scheduler ignores resources that are not requested by the pod.
			continue
		}
		availableResource, ok := availableResources[resource]
		if !ok || resourceRequestExceedsAvailable(resource, podResourceRequest, *availableResource) {
			return false, fmt.Errorf("insufficient %v", resource)
		}
	}
	// check pod num, at least one pod number is available
	if quantity, ok := availableResources[v1.ResourcePods]; ok && quantity.Value() <= 0 {
		return false, fmt.Errorf("insufficient %v", v1.ResourcePods)
	}

	return true, nil
}

// resourceRequestExceedsAvailable compares a pod's resource request against the available
// amount on a node the same way the kube-scheduler does: CPU is tracked in milli-units,
// while all other resources are tracked in whole units.
func resourceRequestExceedsAvailable(resource v1.ResourceName, requested, available resource.Quantity) bool {
	if resource == v1.ResourceCPU {
		return requested.MilliValue() > available.MilliValue()
	}
	return requested.Value() > available.Value()
}

// nodeAvailableResources returns resources mapped to the quanitity available on the node.
func nodeAvailableResources(nodeIndexer podutil.GetPodsAssignedToNodeFunc, node *v1.Node, resourceNames []v1.ResourceName, podUtilization podutil.PodUtilizationFnc) (api.ReferencedResourceList, error) {
	podsOnNode, err := podutil.ListPodsOnANode(node.Name, nodeIndexer, nil)
	if err != nil {
		return nil, err
	}
	nodeUtilization, err := NodeUtilization(podsOnNode, resourceNames, podUtilization)
	if err != nil {
		return nil, err
	}
	remainingResources := api.ReferencedResourceList{}
	for _, name := range resourceNames {
		if IsBasicResource(name) {
			switch name {
			case v1.ResourceCPU:
				remainingResources[name] = resource.NewMilliQuantity(node.Status.Allocatable.Cpu().MilliValue()-nodeUtilization[v1.ResourceCPU].MilliValue(), resource.DecimalSI)
			case v1.ResourceMemory:
				remainingResources[name] = resource.NewQuantity(node.Status.Allocatable.Memory().Value()-nodeUtilization[v1.ResourceMemory].Value(), resource.BinarySI)
			case v1.ResourcePods:
				remainingResources[name] = resource.NewQuantity(node.Status.Allocatable.Pods().Value()-nodeUtilization[v1.ResourcePods].Value(), resource.DecimalSI)
			}
		} else {
			if _, exists := node.Status.Allocatable[name]; exists {
				allocatableResource := node.Status.Allocatable[name]
				remainingResources[name] = resource.NewQuantity(allocatableResource.Value()-nodeUtilization[name].Value(), resource.DecimalSI)
			} else {
				remainingResources[name] = resource.NewQuantity(0, resource.DecimalSI)
			}
		}
	}

	return remainingResources, nil
}

// nodeAvailableResourcesWithPods is like nodeAvailableResources but additionally subtracts the
// resource requests of extraPods, which are treated as if they were already assigned to the node.
func nodeAvailableResourcesWithPods(nodeIndexer podutil.GetPodsAssignedToNodeFunc, node *v1.Node, resourceNames []v1.ResourceName, extraPods []*v1.Pod, podUtilization podutil.PodUtilizationFnc) (api.ReferencedResourceList, error) {
	remainingResources, err := nodeAvailableResources(nodeIndexer, node, resourceNames, podUtilization)
	if err != nil {
		return nil, err
	}

	for _, extraPod := range extraPods {
		extraPodUtilization, err := podUtilization(extraPod)
		if err != nil {
			return nil, err
		}
		for _, name := range resourceNames {
			if name == v1.ResourcePods {
				remainingResources[name].Sub(*resource.NewQuantity(1, resource.DecimalSI))
				continue
			}
			if quantity, ok := extraPodUtilization[name]; ok {
				remainingResources[name].Sub(quantity)
			}
		}
	}

	return remainingResources, nil
}

// NodeUtilization returns the resources requested by the given pods. Only resources supplied in the resourceNames parameter are calculated.
func NodeUtilization(pods []*v1.Pod, resourceNames []v1.ResourceName, podUtilization podutil.PodUtilizationFnc) (api.ReferencedResourceList, error) {
	totalUtilization := api.ReferencedResourceList{}
	for _, name := range resourceNames {
		switch name {
		case v1.ResourceCPU:
			totalUtilization[name] = resource.NewMilliQuantity(0, resource.DecimalSI)
		case v1.ResourceMemory:
			totalUtilization[name] = resource.NewQuantity(0, resource.BinarySI)
		case v1.ResourcePods:
			totalUtilization[name] = resource.NewQuantity(int64(len(pods)), resource.DecimalSI)
		default:
			totalUtilization[name] = resource.NewQuantity(0, resource.DecimalSI)
		}
	}

	for _, pod := range pods {
		podUtil, err := podUtilization(pod)
		if err != nil {
			return nil, err
		}
		for _, name := range resourceNames {
			quantity, ok := podUtil[name]
			if ok && name != v1.ResourcePods {
				// As Quantity.Add says: Add adds the provided y quantity to the current value. If the current value is zero,
				// the format of the quantity will be updated to the format of y.
				totalUtilization[name].Add(quantity)
			}
		}
	}

	return totalUtilization, nil
}

// IsBasicResource checks if resource is basic native.
func IsBasicResource(name v1.ResourceName) bool {
	switch name {
	case v1.ResourceCPU, v1.ResourceMemory, v1.ResourcePods:
		return true
	default:
		return false
	}
}

// GetNodeWeightGivenPodPreferredAffinity returns the weight
// that the pod gives to a node by analyzing the soft node affinity of that pod
// (nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution)
func GetNodeWeightGivenPodPreferredAffinity(pod *v1.Pod, node *v1.Node) int32 {
	totalWeight, err := utils.GetNodeWeightGivenPodPreferredAffinity(pod, node)
	if err != nil {
		return 0
	}
	return totalWeight
}

// GetBestNodeWeightGivenPodPreferredAffinity returns the best weight
// (maximum one) that the pod gives to the best node by analyzing the soft node affinity
// of that pod (nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution)
func GetBestNodeWeightGivenPodPreferredAffinity(pod *v1.Pod, nodes []*v1.Node) int32 {
	var bestWeight int32 = 0
	for _, node := range nodes {
		weight := GetNodeWeightGivenPodPreferredAffinity(pod, node)
		if weight > bestWeight {
			bestWeight = weight
		}
	}
	return bestWeight
}

// PodMatchNodeSelector checks if a pod node selector matches the node label.
func PodMatchNodeSelector(pod *v1.Pod, node *v1.Node) bool {
	matches, err := utils.PodMatchNodeSelector(pod, node)
	if err != nil {
		return false
	}
	return matches
}

// podMatchesInterPodAntiAffinity checks if the pod matches the anti-affinity rule
// of another pod that is already on the given node.
// If a match is found, it returns true.
func podMatchesInterPodAntiAffinity(nodeIndexer podutil.GetPodsAssignedToNodeFunc, pod *v1.Pod, node *v1.Node) (bool, error) {
	if pod.Spec.Affinity == nil || pod.Spec.Affinity.PodAntiAffinity == nil {
		return false, nil
	}

	podsOnNode, err := podutil.ListPodsOnANode(node.Name, nodeIndexer, nil)
	if err != nil {
		return false, fmt.Errorf("error listing all pods: %v", err)
	}
	assignedPodsInNamespace := podutil.GroupByNamespace(podsOnNode)

	for _, term := range utils.GetPodAntiAffinityTerms(pod.Spec.Affinity.PodAntiAffinity) {
		namespaces := utils.GetNamespacesFromPodAffinityTerm(pod, &term)
		selector, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
		if err != nil {
			klog.ErrorS(err, "Unable to convert LabelSelector into Selector")
			return false, err
		}

		for namespace := range namespaces {
			for _, assignedPod := range assignedPodsInNamespace[namespace] {
				if assignedPod.Name == pod.Name || !utils.PodMatchesTermsNamespaceAndSelector(assignedPod, namespaces, selector) {
					klog.V(4).InfoS("Pod doesn't match inter-pod anti-affinity rule of assigned pod on node", "candidatePod", klog.KObj(pod), "assignedPod", klog.KObj(assignedPod))
					continue
				}

				if _, ok := node.Labels[term.TopologyKey]; ok {
					klog.V(1).InfoS("Pod matches inter-pod anti-affinity rule of assigned pod on node", "candidatePod", klog.KObj(pod), "assignedPod", klog.KObj(assignedPod))
					return true, nil
				}
			}
		}
	}

	return false, nil
}

// BuildGetPodsAssignedToNodeFunc establishes an indexer to map the pods and their assigned nodes.
// It returns a function to help us get all the pods that assigned to a node based on the indexer.
func AddNodeSelectorIndexer(nodeInformer cache.SharedIndexInformer, indexerName string, nodeSelector labels.Selector) error {
	return nodeInformer.AddIndexers(cache.Indexers{
		indexerName: func(obj interface{}) ([]string, error) {
			node, ok := obj.(*v1.Node)
			if !ok {
				return []string{}, errors.New("unexpected object")
			}

			if nodeSelector.Matches(labels.Set(node.Labels)) {
				return []string{indexerName}, nil
			}

			return []string{}, nil
		},
	})
}
