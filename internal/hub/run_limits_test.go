package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
)

func TestRunConcurrencyLimits(t *testing.T) {
	hub := newAPITestHub(t, Config{HubName: "Limit Hub", MaxRunsPerUser: 1, MaxRunsPerHost: 1, MaxRunsPerProject: 1})
	if status, body := hub.setup(); status != http.StatusCreated {
		t.Fatalf("setup: %d %s", status, body)
	}
	owner, _ := hub.store.UserByUsername("owner")
	host := startFakeHost(t, hub, owner, "limit-host")
	host.setAnswer(func(method string, params json.RawMessage) (any, string) { return map[string]any{}, "" })

	status, body := hub.do(nil, http.MethodPost, "/api/v1/hosts/"+host.hostID+"/runs", map[string]any{
		"agent": "opencode", "cwd": "/work/one", "mode": "structured",
	}, nil)
	expectStatus(t, status, http.StatusAccepted, body, "first run")
	status, body = hub.do(nil, http.MethodPost, "/api/v1/hosts/"+host.hostID+"/runs", map[string]any{
		"agent": "opencode", "cwd": "/work/two", "mode": "structured",
	}, nil)
	expectStatus(t, status, http.StatusTooManyRequests, body, "second run")
	if !jsonContains(body, `"reason":"run_limit"`) {
		t.Fatalf("limit reason missing: %s", body)
	}
}

func TestRunConcurrencyLimitIsAtomicUnderConcurrency(t *testing.T) {
	hub := newAPITestHub(t, Config{HubName: "Limit Hub", MaxRunsPerUser: 1, MaxRunsPerHost: 1, MaxRunsPerProject: 1})
	if status, body := hub.setup(); status != http.StatusCreated {
		t.Fatalf("setup: %d %s", status, body)
	}
	owner, _ := hub.store.UserByUsername("owner")
	host := startFakeHost(t, hub, owner, "limit-race-host")
	host.setAnswer(func(method string, params json.RawMessage) (any, string) { return map[string]any{}, "" })

	const workers = 8
	var wg sync.WaitGroup
	results := make(chan int, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload, err := json.Marshal(map[string]any{
				"agent": "opencode", "cwd": fmt.Sprintf("/work/race-%d", i), "mode": "structured",
			})
			if err != nil {
				errs <- err
				return
			}
			req, err := http.NewRequest(http.MethodPost, hub.http.URL+"/api/v1/hosts/"+host.hostID+"/runs", bytes.NewReader(payload))
			if err != nil {
				errs <- err
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Nexus-Request", "1")
			res, err := hub.client.Do(req)
			if err != nil {
				errs <- err
				return
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			results <- res.StatusCode
		}(i)
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent start failed: %v", err)
	}
	accepted, limited := 0, 0
	for status := range results {
		switch status {
		case http.StatusAccepted:
			accepted++
		case http.StatusTooManyRequests:
			limited++
		default:
			t.Fatalf("unexpected status %d", status)
		}
	}
	if accepted != 1 || limited != workers-1 {
		t.Fatalf("limit race: accepted=%d limited=%d, want 1/%d", accepted, limited, workers-1)
	}
	if active := hub.store.CountActiveRunsForHost(host.hostID); active != 1 {
		t.Fatalf("active runs: got %d, want 1", active)
	}
}
