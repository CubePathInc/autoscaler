/*
Copyright 2024 The Kubernetes Authors.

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

package cubepath

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/autoscaler/cluster-autoscaler/cloudprovider"
	"k8s.io/autoscaler/cluster-autoscaler/config"
	"k8s.io/klog/v2"
	schedulerframework "k8s.io/kubernetes/pkg/scheduler/framework"
)

// How long a call keeps retrying while the API answers 409 (another task running on the
// cluster) before giving up and returning the error to the autoscaler core.
//
// DeleteNodes runs in a goroutine of the core's deletion batcher, so waiting there does not
// hold up the main loop; when it returns an error the core removes the ToBeDeleted taint
// (delete_in_batch.go: CleanUpAndRecordFailedScaleDownEvent) and the node is a candidate again.
// IncreaseSize runs in the main loop, but an error puts the group in scale-up backoff for
// 5 minutes at least (--initial-node-group-backoff-duration), so it is worth waiting longer.
var (
	busyPollInterval  = 5 * time.Second
	deleteBusyWindow  = 30 * time.Second // per node
	scaleUpBusyWindow = 60 * time.Second
)

// retryWhileBusy runs op, repeating it every busyPollInterval while it fails with errAPIBusy,
// for at most window. Any other result, success or error, is returned at once.
func retryWhileBusy(window time.Duration, op func() error) error {
	deadline := time.Now().Add(window)
	for {
		err := op()
		if err == nil || !errors.Is(err, errAPIBusy) {
			return err
		}
		if time.Now().Add(busyPollInterval).After(deadline) {
			return err
		}
		time.Sleep(busyPollInterval)
	}
}

type cubePathNodeGroup struct {
	manager  *cubePathManager
	nodePool *NodePool
}

func (n *cubePathNodeGroup) MaxSize() int {
	return n.nodePool.MaxNodes
}

func (n *cubePathNodeGroup) MinSize() int {
	return n.nodePool.MinNodes
}

func (n *cubePathNodeGroup) TargetSize() (int, error) {
	return n.nodePool.DesiredNodes, nil
}

func (n *cubePathNodeGroup) IncreaseSize(delta int) error {
	if delta <= 0 {
		return fmt.Errorf("delta must be positive, have: %d", delta)
	}

	targetSize := n.nodePool.DesiredNodes + delta
	if targetSize > n.nodePool.MaxNodes {
		return fmt.Errorf("size increase too large: current %d desired %d max %d", n.nodePool.DesiredNodes, targetSize, n.nodePool.MaxNodes)
	}

	klog.V(4).Infof("Scaling node pool %s to %d", n.nodePool.UUID, targetSize)
	err := retryWhileBusy(scaleUpBusyWindow, func() error {
		return n.manager.client.ScaleNodePool(n.nodePool.UUID, targetSize)
	})
	if err != nil {
		return fmt.Errorf("failed to scale node pool %s: %w", n.nodePool.UUID, err)
	}

	n.nodePool.DesiredNodes = targetSize
	return nil
}

func (n *cubePathNodeGroup) AtomicIncreaseSize(delta int) error {
	return cloudprovider.ErrNotImplemented
}

func (n *cubePathNodeGroup) DeleteNodes(nodes []*apiv1.Node) error {
	for _, node := range nodes {
		nodeID := nodeIDFromProvider(node)
		if nodeID == "" {
			return fmt.Errorf("cannot determine node ID for %s", node.Name)
		}

		vpsID, err := strconv.Atoi(nodeID)
		if err != nil {
			return fmt.Errorf("invalid VPS ID %q for node %s: %v", nodeID, node.Name, err)
		}

		klog.V(4).Infof("Deleting node %s (VPS %d) from pool %s", node.Name, vpsID, n.nodePool.UUID)
		err = retryWhileBusy(deleteBusyWindow, func() error {
			return n.manager.client.DeleteNode(n.nodePool.UUID, vpsID)
		})
		if err != nil {
			return fmt.Errorf("failed to delete node %s: %w", nodeID, err)
		}

		n.nodePool.DesiredNodes--
	}
	return nil
}

func (n *cubePathNodeGroup) ForceDeleteNodes(nodes []*apiv1.Node) error {
	return cloudprovider.ErrNotImplemented
}

// DecreaseTargetSize lowers desired_nodes in the API to cancel a scale-up that was never
// fulfilled: the autoscaler calls it when the pool's target stays above the nodes that
// registered. It used to change only the copy in memory, which the next Refresh replaced
// with the API's value, so the difference never went away and the autoscaler skipped every
// iteration ("Some node group target size was fixed"), scaling neither up nor down.
// It never removes a worker: a target below the workers the API lists is refused (the API
// would destroy the newest ones to reach it); those go through DeleteNodes.
func (n *cubePathNodeGroup) DecreaseTargetSize(delta int) error {
	if delta >= 0 {
		return fmt.Errorf("size decrease must be negative, have: %d", delta)
	}
	targetSize := n.nodePool.DesiredNodes + delta
	if targetSize < n.nodePool.MinNodes {
		return fmt.Errorf("size decrease too small: current %d desired %d min %d", n.nodePool.DesiredNodes, targetSize, n.nodePool.MinNodes)
	}
	if workers := len(n.nodePool.Nodes); targetSize < workers {
		return fmt.Errorf("size decrease would delete existing nodes: pool %s has %d workers, desired %d", n.nodePool.UUID, workers, targetSize)
	}

	klog.V(2).Infof("Decreasing target size of node pool %s from %d to %d", n.nodePool.UUID, n.nodePool.DesiredNodes, targetSize)
	if err := n.manager.client.ScaleNodePool(n.nodePool.UUID, targetSize); err != nil {
		return fmt.Errorf("failed to decrease target size of node pool %s: %w", n.nodePool.UUID, err)
	}
	n.nodePool.DesiredNodes = targetSize
	return nil
}

func (n *cubePathNodeGroup) Id() string {
	return n.nodePool.UUID
}

func (n *cubePathNodeGroup) Debug() string {
	return fmt.Sprintf("node pool %s (min:%d max:%d desired:%d)", n.nodePool.UUID, n.nodePool.MinNodes, n.nodePool.MaxNodes, n.nodePool.DesiredNodes)
}

func (n *cubePathNodeGroup) Nodes() ([]cloudprovider.Instance, error) {
	instances := make([]cloudprovider.Instance, 0, len(n.nodePool.Nodes))
	for _, worker := range n.nodePool.Nodes {
		instances = append(instances, cloudprovider.Instance{
			Id:     providerIDPrefix + strconv.Itoa(worker.VPSID),
			Status: toInstanceStatus(worker, n.nodePool.Plan),
		})
	}
	return instances, nil
}

func (n *cubePathNodeGroup) TemplateNodeInfo() (*schedulerframework.NodeInfo, error) {
	labels := make(map[string]string, len(n.nodePool.Labels)+1)
	for k, v := range n.nodePool.Labels {
		labels[k] = v
	}
	labels[apiv1.LabelInstanceType] = n.nodePool.Plan.Name
	var taints []apiv1.Taint
	for _, t := range n.nodePool.Taints {
		taints = append(taints, apiv1.Taint{Key: t.Key, Value: t.Value, Effect: apiv1.TaintEffect(t.Effect)})
	}
	node := apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   fmt.Sprintf("cubepath-%s-template", n.nodePool.UUID),
			Labels: labels,
		},
		Spec: apiv1.NodeSpec{Taints: taints},
		Status: apiv1.NodeStatus{
			Capacity: apiv1.ResourceList{
				apiv1.ResourcePods:             *resource.NewQuantity(110, resource.DecimalSI),
				apiv1.ResourceCPU:              *resource.NewQuantity(int64(n.nodePool.Plan.CPU), resource.DecimalSI),
				apiv1.ResourceMemory:           *resource.NewQuantity(int64(n.nodePool.Plan.RAM)*1024*1024, resource.DecimalSI),
				apiv1.ResourceEphemeralStorage: *resource.NewQuantity(int64(n.nodePool.Plan.Storage)*1024*1024*1024, resource.DecimalSI),
			},
			Conditions: cloudprovider.BuildReadyConditions(),
		},
	}
	node.Status.Allocatable = node.Status.Capacity

	nodeInfo := schedulerframework.NewNodeInfo(cloudprovider.BuildKubeProxy(n.nodePool.UUID))
	nodeInfo.SetNode(&node)

	return nodeInfo, nil
}

func (n *cubePathNodeGroup) Exist() bool {
	return true
}

func (n *cubePathNodeGroup) Create() (cloudprovider.NodeGroup, error) {
	return nil, cloudprovider.ErrNotImplemented
}

func (n *cubePathNodeGroup) Delete() error {
	return cloudprovider.ErrNotImplemented
}

func (n *cubePathNodeGroup) Autoprovisioned() bool {
	return false
}

func (n *cubePathNodeGroup) GetOptions(defaults config.NodeGroupAutoscalingOptions) (*config.NodeGroupAutoscalingOptions, error) {
	return nil, cloudprovider.ErrNotImplemented
}

// spotCapacityUnavailableCode is the ErrorCode of a spot worker whose server could not be
// created because there was no spot capacity.
const spotCapacityUnavailableCode = "SPOT_CAPACITY_UNAVAILABLE"

func toInstanceStatus(worker Worker, plan Plan) *cloudprovider.InstanceStatus {
	st := &cloudprovider.InstanceStatus{}
	// A spot worker whose VPS failed had no room to be created. Reporting it as a failed
	// creation makes the core back the group off (with --expander=priority the next
	// scale-up goes to another pool) and delete the node. Non-spot failures are unchanged.
	if worker.VPSStatus == "failed" && plan.Spot {
		st.State = cloudprovider.InstanceCreating
		st.ErrorInfo = &cloudprovider.InstanceErrorInfo{
			ErrorClass:   cloudprovider.OutOfResourcesErrorClass,
			ErrorCode:    spotCapacityUnavailableCode,
			ErrorMessage: "CubePath could not create the spot server: no spot capacity",
		}
		return st
	}
	switch worker.K8sStatus {
	case "ready":
		st.State = cloudprovider.InstanceRunning
	case "pending", "provisioning", "joining":
		st.State = cloudprovider.InstanceCreating
	case "draining", "removed":
		st.State = cloudprovider.InstanceDeleting
	default:
		st.State = cloudprovider.InstanceRunning
	}
	return st
}

func nodeIDFromProvider(node *apiv1.Node) string {
	if node.Spec.ProviderID != "" {
		return strings.TrimPrefix(node.Spec.ProviderID, providerIDPrefix)
	}
	return ""
}
