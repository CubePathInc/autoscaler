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
