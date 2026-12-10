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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/autoscaler/cluster-autoscaler/cloudprovider"
)

type recordedRequest struct {
	method string
	path   string
	body   map[string]int
}

// fakeAPI serves the node pool listing with `desired` and `workers`, and records every
// request; a PATCH of desired_nodes changes what the next listing returns, as the API does.
type fakeAPI struct {
	mu       sync.Mutex
	desired  int
	workers  int
	status   int
	requests []recordedRequest
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req := recordedRequest{method: r.Method, path: r.URL.Path}
	if data, _ := io.ReadAll(r.Body); len(data) > 0 {
		_ = json.Unmarshal(data, &req.body)
	}
	f.requests = append(f.requests, req)
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	switch r.Method {
	case http.MethodGet:
		nodes := make([]Worker, f.workers)
		for i := range nodes {
			nodes[i] = Worker{VPSID: 100 + i, K8sStatus: "ready"}
		}
		_ = json.NewEncoder(w).Encode([]NodePool{{
			UUID: "pool-1", DesiredNodes: f.desired, MinNodes: 1, MaxNodes: 6, AutoScale: true, Nodes: nodes,
		}})
	case http.MethodPatch:
		f.desired = req.body["desired_nodes"]
		_, _ = w.Write([]byte(`{"detail":"ok"}`))
	}
}

func (f *fakeAPI) patches() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedRequest
	for _, r := range f.requests {
		if r.method == http.MethodPatch {
			out = append(out, r)
		}
	}
	return out
}

func newTestGroup(t *testing.T, api *fakeAPI) (*cubePathManager, *cubePathNodeGroup) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	m := &cubePathManager{client: newAPIClient(srv.URL, "token", "cluster-1")}
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return m, &cubePathNodeGroup{manager: m, nodePool: m.nodePools[0]}
}

// The pool of 6/12/26: desired 4 in the API with 3 workers. The decrease reaches the API, so
// the next Refresh no longer brings the 4 back.
func TestDecreaseTargetSizePersistsThroughRefresh(t *testing.T) {
	api := &fakeAPI{desired: 4, workers: 3}
	m, g := newTestGroup(t, api)

	if err := g.DecreaseTargetSize(-1); err != nil {
		t.Fatalf("DecreaseTargetSize: %v", err)
	}
	patches := api.patches()
	if len(patches) != 1 || patches[0].path != "/kubernetes/cluster-1/node-pools/pool-1" || patches[0].body["desired_nodes"] != 3 {
		t.Fatalf("want one PATCH of desired_nodes 3 on the pool, got %+v", patches)
	}

	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	g = &cubePathNodeGroup{manager: m, nodePool: m.nodePools[0]}
	if size, _ := g.TargetSize(); size != 3 {
		t.Fatalf("target size after refresh: want 3, got %d", size)
	}
}

// A target below the workers the API lists would make the API destroy the newest ones:
// refused, and nothing is sent.
func TestDecreaseTargetSizeNeverRemovesWorkers(t *testing.T) {
	api := &fakeAPI{desired: 4, workers: 4}
	_, g := newTestGroup(t, api)

	if err := g.DecreaseTargetSize(-1); err == nil {
		t.Fatal("want an error for a target below the existing workers")
	}
	if p := api.patches(); len(p) != 0 {
		t.Fatalf("want no PATCH, got %+v", p)
	}
	if size, _ := g.TargetSize(); size != 4 {
		t.Fatalf("target size: want 4 unchanged, got %d", size)
	}
}

func TestDecreaseTargetSizeRejectsBadDeltasAndMinimum(t *testing.T) {
	api := &fakeAPI{desired: 2, workers: 1}
	_, g := newTestGroup(t, api)

	for _, delta := range []int{0, 1, -2} { // -2 would go below min_nodes 1
		if err := g.DecreaseTargetSize(delta); err == nil {
			t.Fatalf("delta %d: want an error", delta)
		}
	}
	if p := api.patches(); len(p) != 0 {
		t.Fatalf("want no PATCH, got %+v", p)
	}
}

// An API error leaves the target as it was, so the autoscaler sees the failure and retries.
func TestDecreaseTargetSizeKeepsTargetOnAPIError(t *testing.T) {
	api := &fakeAPI{desired: 4, workers: 3}
	_, g := newTestGroup(t, api)
	api.mu.Lock()
	api.status = http.StatusBadRequest
	api.mu.Unlock()

	if err := g.DecreaseTargetSize(-1); err == nil {
		t.Fatal("want the API error")
	}
	if size, _ := g.TargetSize(); size != 4 {
		t.Fatalf("target size: want 4 unchanged, got %d", size)
	}
}

func TestTemplateNodeInfoCopiesPoolLabelsAndTaints(t *testing.T) {
	g := &cubePathNodeGroup{nodePool: &NodePool{
		UUID: "pool-1",
		Plan: Plan{Name: "gp.small.spot", CPU: 2, RAM: 4096, Storage: 40, Spot: true},
		Labels: map[string]string{
			"cubepath.com/capacity-type": "spot",
			"team":                       "a",
			apiv1.LabelInstanceType:      "pool-tries-to-override",
		},
		Taints: []Taint{{Key: "spot", Value: "true", Effect: "NoSchedule"}},
	}}
	info, err := g.TemplateNodeInfo()
	if err != nil {
		t.Fatal(err)
	}
	node := info.Node()
	if node.Labels["cubepath.com/capacity-type"] != "spot" || node.Labels["team"] != "a" {
		t.Fatalf("labels not copied: %v", node.Labels)
	}
	if node.Labels[apiv1.LabelInstanceType] != "gp.small.spot" {
		t.Fatalf("instance-type must stay the plan name, got %q", node.Labels[apiv1.LabelInstanceType])
	}
	if len(node.Spec.Taints) != 1 || node.Spec.Taints[0].Key != "spot" || node.Spec.Taints[0].Value != "true" || node.Spec.Taints[0].Effect != apiv1.TaintEffectNoSchedule {
		t.Fatalf("taints not copied: %+v", node.Spec.Taints)
	}
}

func TestTemplateNodeInfoWithoutLabelsOrTaints(t *testing.T) {
	g := &cubePathNodeGroup{nodePool: &NodePool{UUID: "p", Plan: Plan{Name: "gp.small"}}}
	info, err := g.TemplateNodeInfo()
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Node().Labels) != 1 || len(info.Node().Spec.Taints) != 0 {
		t.Fatalf("unexpected: %v %v", info.Node().Labels, info.Node().Spec.Taints)
	}
}

func nodesOf(t *testing.T, plan Plan, workers ...Worker) []cloudprovider.Instance {
	t.Helper()
	g := &cubePathNodeGroup{nodePool: &NodePool{UUID: "p", Plan: plan, Nodes: workers}}
	inst, err := g.Nodes()
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

func TestNodesFailedSpotWorkerIsOutOfResources(t *testing.T) {
	inst := nodesOf(t, Plan{Spot: true}, Worker{VPSID: 7, VPSStatus: "failed", K8sStatus: "pending"})
	st := inst[0].Status
	if st.State != cloudprovider.InstanceCreating || st.ErrorInfo == nil {
		t.Fatalf("want creating with error info, got %+v", st)
	}
	e := st.ErrorInfo
	if e.ErrorClass != cloudprovider.OutOfResourcesErrorClass || e.ErrorCode != "SPOT_CAPACITY_UNAVAILABLE" ||
		e.ErrorMessage != "CubePath could not create the spot server: no spot capacity" {
		t.Fatalf("wrong error info: %+v", e)
	}
	if inst[0].Id != providerIDPrefix+"7" {
		t.Fatalf("wrong id %q", inst[0].Id)
	}
}

func TestNodesFailedNonSpotWorkerUnchanged(t *testing.T) {
	inst := nodesOf(t, Plan{Spot: false}, Worker{VPSID: 7, VPSStatus: "failed", K8sStatus: "pending"})
	if inst[0].Status.ErrorInfo != nil || inst[0].Status.State != cloudprovider.InstanceCreating {
		t.Fatalf("non-spot failure must be as before, got %+v", inst[0].Status)
	}
}

func TestNodesHealthySpotWorkerHasNoError(t *testing.T) {
	inst := nodesOf(t, Plan{Spot: true}, Worker{VPSID: 8, VPSStatus: "running", K8sStatus: "ready"})
	if inst[0].Status.ErrorInfo != nil || inst[0].Status.State != cloudprovider.InstanceRunning {
		t.Fatalf("got %+v", inst[0].Status)
	}
}

func TestTemplateNodeInfoCopiesEveryTaintEffect(t *testing.T) {
	g := &cubePathNodeGroup{nodePool: &NodePool{UUID: "p", Plan: Plan{Name: "gp.small"}, Taints: []Taint{
		{Key: "a", Value: "x", Effect: "NoSchedule"},
		{Key: "b", Value: "", Effect: "PreferNoSchedule"},
		{Key: "c", Effect: "NoExecute"},
	}}}
	info, err := g.TemplateNodeInfo()
	if err != nil {
		t.Fatal(err)
	}
	want := []apiv1.Taint{
		{Key: "a", Value: "x", Effect: apiv1.TaintEffectNoSchedule},
		{Key: "b", Effect: apiv1.TaintEffectPreferNoSchedule},
		{Key: "c", Effect: apiv1.TaintEffectNoExecute},
	}
	got := info.Node().Spec.Taints
	if len(got) != len(want) {
		t.Fatalf("taints: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("taint %d: want %+v got %+v", i, want[i], got[i])
		}
	}
}

// The field names of the API contract: a wrong json tag would leave Spot=false or drop the
// labels and taints without any other test noticing, as those build the structs in Go.
func TestListNodePoolsDecodesSpotLabelsAndTaints(t *testing.T) {
	body := `[{"uuid":"pool-s","name":"spot","desired_nodes":2,"min_nodes":0,"max_nodes":5,"auto_scale":true,
		"plan":{"id":9,"name":"gp.small.spot","ram":4096,"cpu":2,"storage":40,"price_per_hour":0.01,"spot":true},
		"labels":{"cubepath.com/capacity-type":"spot"},
		"taints":[{"key":"spot","value":"true","effect":"NoSchedule"},{"key":"x","value":"","effect":"NoExecute"}],
		"nodes":[{"vps_id":7,"vps_name":"w","vps_status":"failed","k8s_status":"pending","node_name":""}]}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	pools, err := newAPIClient(srv.URL, "token", "cluster-1").ListNodePools()
	if err != nil || len(pools) != 1 {
		t.Fatalf("list: %v %v", pools, err)
	}
	p := pools[0]
	if !p.Plan.Spot || p.Labels["cubepath.com/capacity-type"] != "spot" {
		t.Fatalf("spot or labels not decoded: %+v", p)
	}
	if len(p.Taints) != 2 || p.Taints[0] != (Taint{Key: "spot", Value: "true", Effect: "NoSchedule"}) || p.Taints[1].Effect != "NoExecute" {
		t.Fatalf("taints not decoded: %+v", p.Taints)
	}
	if p.Nodes[0].VPSStatus != "failed" {
		t.Fatalf("worker not decoded: %+v", p.Nodes[0])
	}
}

// A failed spot worker reaches DeleteNodes as a node made up by the core, with only the
// ProviderID; the DELETE must go to that VPS.
func TestDeleteNodesAcceptsFailedWorkerFromProviderID(t *testing.T) {
	api := &fakeAPI{desired: 2, workers: 2}
	_, g := newTestGroup(t, api)
	node := &apiv1.Node{Spec: apiv1.NodeSpec{ProviderID: providerIDPrefix + "7"}}
	node.Name = "spot-7"
	if err := g.DeleteNodes([]*apiv1.Node{node}); err != nil {
		t.Fatalf("DeleteNodes: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	last := api.requests[len(api.requests)-1]
	if last.method != http.MethodDelete || last.path != "/kubernetes/cluster-1/node-pools/pool-1/nodes/7" {
		t.Fatalf("unexpected request: %+v", last)
	}
}
