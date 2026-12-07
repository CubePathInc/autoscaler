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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "k8s.io/api/core/v1"
)

// busyAPI answers the first `busy` PATCH/DELETE requests (and every GET while listBusy is
// set) with the 409 the real API sends when the cluster has an active task, then `code`.
type busyAPI struct {
	mu       sync.Mutex
	busy     int
	code     int // answer once not busy; 0 means 200
	listBusy bool
	writes   int
	lists    int
}

func (b *busyAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.Method == http.MethodGet {
		b.lists++
		if b.listBusy {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"detail":"Cluster has an active task"}`))
			return
		}
		_ = json.NewEncoder(w).Encode([]NodePool{{UUID: "pool-1", DesiredNodes: 2, MinNodes: 1, MaxNodes: 6, AutoScale: true,
			Nodes: []Worker{{VPSID: 100, K8sStatus: "ready"}, {VPSID: 101, K8sStatus: "ready"}}}})
		return
	}
	b.writes++
	if b.busy > 0 {
		b.busy--
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"detail":"Cluster has an active task (TaskType.remove_kubernetes_worker)"}`))
		return
	}
	if b.code != 0 {
		w.WriteHeader(b.code)
		_, _ = w.Write([]byte(`{"detail":"nope"}`))
		return
	}
	_, _ = w.Write([]byte(`{"detail":"ok"}`))
}

func (b *busyAPI) writeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.writes
}

// fastRetry makes the retry window small enough for a test: 5 attempts in all.
func fastRetry(t *testing.T) {
	t.Helper()
	oi, od, os := busyPollInterval, deleteBusyWindow, scaleUpBusyWindow
	busyPollInterval, deleteBusyWindow, scaleUpBusyWindow = 10*time.Millisecond, 45*time.Millisecond, 45*time.Millisecond
	t.Cleanup(func() { busyPollInterval, deleteBusyWindow, scaleUpBusyWindow = oi, od, os })
}

func newBusyGroup(t *testing.T, api *busyAPI) (*cubePathManager, *cubePathNodeGroup) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	m := &cubePathManager{client: newAPIClient(srv.URL, "token", "cluster-1")}
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return m, &cubePathNodeGroup{manager: m, nodePool: m.nodePools[0]}
}

func nodeWithVPS(id string) *apiv1.Node {
	n := &apiv1.Node{}
	n.Name = "node-" + id
	n.Spec.ProviderID = providerIDPrefix + id
	return n
}

func TestAPIClientTurnsConflictIntoBusyError(t *testing.T) {
	api := &busyAPI{busy: 1}
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := newAPIClient(srv.URL, "token", "cluster-1")

	err := c.DeleteNode("pool-1", 100)
	if !errors.Is(err, errAPIBusy) {
		t.Fatalf("want errAPIBusy, got %v", err)
	}
	if !strings.Contains(err.Error(), "remove_kubernetes_worker") {
		t.Fatalf("the API's explanation should be in the error, got %v", err)
	}
	if err := c.ScaleNodePool("pool-1", 3); err != nil {
		t.Fatalf("a non-busy call should succeed: %v", err)
	}
}

func TestDeleteNodesRetriesWhileBusy(t *testing.T) {
	fastRetry(t)
	api := &busyAPI{busy: 2}
	_, g := newBusyGroup(t, api)

	if err := g.DeleteNodes([]*apiv1.Node{nodeWithVPS("100")}); err != nil {
		t.Fatalf("DeleteNodes: %v", err)
	}
	if got := api.writeCount(); got != 3 {
		t.Fatalf("want 3 DELETE requests (2 busy + 1 ok), got %d", got)
	}
	if g.nodePool.DesiredNodes != 1 {
		t.Fatalf("desired after delete: want 1, got %d", g.nodePool.DesiredNodes)
	}
}

// The case of 6/12: the API stays busy; the error reaches the core (which removes the taint)
// and the group does not count the node as deleted.
func TestDeleteNodesBusyUntilBoundIsAnError(t *testing.T) {
	fastRetry(t)
	api := &busyAPI{busy: 1000}
	_, g := newBusyGroup(t, api)

	err := g.DeleteNodes([]*apiv1.Node{nodeWithVPS("100"), nodeWithVPS("101")})
	if !errors.Is(err, errAPIBusy) {
		t.Fatalf("want a busy error, got %v", err)
	}
	if g.nodePool.DesiredNodes != 2 {
		t.Fatalf("desired must not change: want 2, got %d", g.nodePool.DesiredNodes)
	}
	if got := api.writeCount(); got < 2 || got > 6 {
		t.Fatalf("want a few bounded attempts on the first node only, got %d", got)
	}
}

func TestDeleteNodesOtherAPIErrorIsNotRetried(t *testing.T) {
	fastRetry(t)
	api := &busyAPI{code: http.StatusBadRequest}
	_, g := newBusyGroup(t, api)

	err := g.DeleteNodes([]*apiv1.Node{nodeWithVPS("100")})
	if err == nil || errors.Is(err, errAPIBusy) || !strings.Contains(err.Error(), "400") {
		t.Fatalf("want the 400 error, got %v", err)
	}
	if got := api.writeCount(); got != 1 {
		t.Fatalf("want a single request, got %d", got)
	}
	if g.nodePool.DesiredNodes != 2 {
		t.Fatalf("desired must not change: want 2, got %d", g.nodePool.DesiredNodes)
	}
}

func TestIncreaseSizeRetriesWhileBusy(t *testing.T) {
	fastRetry(t)
	api := &busyAPI{busy: 2}
	_, g := newBusyGroup(t, api)

	if err := g.IncreaseSize(1); err != nil {
		t.Fatalf("IncreaseSize: %v", err)
	}
	if got := api.writeCount(); got != 3 {
		t.Fatalf("want 3 PATCH requests, got %d", got)
	}
	if g.nodePool.DesiredNodes != 3 {
		t.Fatalf("desired: want 3, got %d", g.nodePool.DesiredNodes)
	}
}

// No phantom nodes: a busy answer that outlasts the bound is an error and the target stays.
func TestIncreaseSizeBusyUntilBoundIsAnError(t *testing.T) {
	fastRetry(t)
	api := &busyAPI{busy: 1000}
	_, g := newBusyGroup(t, api)

	err := g.IncreaseSize(1)
	if !errors.Is(err, errAPIBusy) {
		t.Fatalf("want a busy error, got %v", err)
	}
	if g.nodePool.DesiredNodes != 2 {
		t.Fatalf("desired must not change: want 2, got %d", g.nodePool.DesiredNodes)
	}
}

func TestIncreaseSizeOtherAPIErrorIsNotRetried(t *testing.T) {
	fastRetry(t)
	api := &busyAPI{code: http.StatusInternalServerError}
	_, g := newBusyGroup(t, api)

	err := g.IncreaseSize(1)
	if err == nil || errors.Is(err, errAPIBusy) || !strings.Contains(err.Error(), "500") {
		t.Fatalf("want the 500 error, got %v", err)
	}
	if got := api.writeCount(); got != 1 {
		t.Fatalf("want a single request, got %d", got)
	}
	if g.nodePool.DesiredNodes != 2 {
		t.Fatalf("desired must not change: want 2, got %d", g.nodePool.DesiredNodes)
	}
}

// DecreaseTargetSize makes one attempt: busy is an error and nothing changes.
func TestDecreaseTargetSizeBusyIsAnErrorWithoutStateChange(t *testing.T) {
	fastRetry(t)
	api := &busyAPI{busy: 1000}
	srv := httptest.NewServer(api)
	defer srv.Close()
	m := &cubePathManager{client: newAPIClient(srv.URL, "token", "cluster-1")}
	pool := &NodePool{UUID: "pool-1", DesiredNodes: 3, MinNodes: 1, MaxNodes: 6, Nodes: []Worker{{VPSID: 100}, {VPSID: 101}}}
	g := &cubePathNodeGroup{manager: m, nodePool: pool}

	err := g.DecreaseTargetSize(-1)
	if !errors.Is(err, errAPIBusy) {
		t.Fatalf("want a busy error, got %v", err)
	}
	if pool.DesiredNodes != 3 {
		t.Fatalf("desired must not change: want 3, got %d", pool.DesiredNodes)
	}
	if got := api.writeCount(); got != 1 {
		t.Fatalf("want a single request, got %d", got)
	}
}

// Refresh on a busy listing is an error and keeps the pools it already had.
func TestRefreshBusyIsAnErrorAndKeepsPools(t *testing.T) {
	api := &busyAPI{}
	m, _ := newBusyGroup(t, api)
	before := m.nodePools

	api.mu.Lock()
	api.listBusy = true
	api.mu.Unlock()

	err := m.Refresh()
	if !errors.Is(err, errAPIBusy) {
		t.Fatalf("want a busy error, got %v", err)
	}
	if len(m.nodePools) != 1 || m.nodePools[0] != before[0] {
		t.Fatalf("pools must be kept on a busy listing, got %+v", m.nodePools)
	}
}

// A request that outlasts the client timeout is a plain error: not busy, not retried.
func TestRequestTimeoutIsAPlainErrorAndNotRetried(t *testing.T) {
	fastRetry(t)
	var mu sync.Mutex
	hits := 0
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	c := newAPIClient(srv.URL, "token", "cluster-1")
	if c.httpClient.Timeout != apiRequestTimeout {
		t.Fatalf("want the client timeout %v, got %v", apiRequestTimeout, c.httpClient.Timeout)
	}
	c.httpClient.Timeout = 30 * time.Millisecond
	m := &cubePathManager{client: c}
	g := &cubePathNodeGroup{manager: m, nodePool: &NodePool{UUID: "pool-1", DesiredNodes: 2, MinNodes: 1, MaxNodes: 6}}

	start := time.Now()
	err := g.IncreaseSize(1)
	if err == nil || errors.Is(err, errAPIBusy) {
		t.Fatalf("want a plain timeout error, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("returned too late: %v", time.Since(start))
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Fatalf("a timeout must not be retried: want 1 request, got %d", hits)
	}
	if g.nodePool.DesiredNodes != 2 {
		t.Fatalf("desired must not change: want 2, got %d", g.nodePool.DesiredNodes)
	}
}
