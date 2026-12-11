// Package fleet collects bounded, independently timed SSH observations.
package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/state"
	"uniondeploy/internal/transport"
)

type HostStatus struct {
	Name       string            `json:"name"`
	Address    string            `json:"address"`
	Reachable  bool              `json:"reachable"`
	Complete   bool              `json:"complete"`
	ReceivedAt time.Time         `json:"receivedAt"`
	Status     *api.StatusResult `json:"status,omitempty"`
	ErrorCode  string            `json:"errorCode,omitempty"`
	NextAction string            `json:"nextAction,omitempty"`
}
type FleetStatus struct {
	APIVersion string       `json:"apiVersion"`
	Hosts      []HostStatus `json:"hosts"`
}

type Caller func(context.Context, inventory.Host, api.Request) (api.Response, error)

// Collect keeps inventory order and caps simultaneous SSH sessions at four.
// Each host has its own deadline; an unreachable VPS cannot cancel the others.
func Collect(ctx context.Context, inv inventory.Inventory, call Caller) FleetStatus {
	result := FleetStatus{APIVersion: api.Version, Hosts: make([]HostStatus, len(inv.Hosts))}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(4, len(inv.Hosts)) {
		wg.Go(func() {
			for i := range jobs {
				result.Hosts[i] = CollectHost(ctx, inv.Hosts[i], call)
			}
		})
	}
	for i := range inv.Hosts {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return result
}

func CollectHost(ctx context.Context, host inventory.Host, call Caller) (v HostStatus) {
	v = HostStatus{Name: host.Name, Address: host.Address}
	defer func() {
		v.ReceivedAt = time.Now().UTC()
		if v.ErrorCode != "" {
			v.NextAction = state.NextAction(v.ErrorCode)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req := api.Request{APIVersion: api.Version, Method: api.Status, Limit: 200}
	seen := map[string]bool{}
	for page := 0; page < 50; page++ {
		if ctx.Err() != nil {
			v.ErrorCode = "agent_unavailable"
			if v.Status != nil {
				v.ErrorCode = "status_incomplete"
			}
			return
		}
		response, err := call(ctx, host, req)
		if err != nil {
			v.ErrorCode = "agent_unavailable"
			if v.Status != nil {
				v.ErrorCode = "status_incomplete"
			} else if errors.Is(err, transport.ErrAgentNotInstalled) {
				v.ErrorCode = "agent_not_installed"
			}
			return
		}
		v.Reachable = true
		if response.Error != nil {
			v.ErrorCode = string(response.Error.Code)
			return
		}
		var part api.StatusResult
		if json.Unmarshal(response.Result, &part) != nil || part.ObservedAt.IsZero() || part.Resource != nil {
			v.ErrorCode = "invalid_status_response"
			return
		}
		if v.Status == nil {
			v.Status = &part
		} else {
			v.Status.Resources = append(v.Status.Resources, part.Resources...)
		}
		v.Status.NextCursor = part.NextCursor
		if part.NextCursor == "" {
			v.Complete = true
			return
		}
		// Do not trust a remote cursor to advance or even conform to this protocol.
		if _, err := api.ParseCursor(part.NextCursor); err != nil || seen[part.NextCursor] {
			v.ErrorCode = "invalid_status_cursor"
			return
		}
		seen[part.NextCursor] = true
		req.Cursor = part.NextCursor
	}
	v.ErrorCode = "status_page_limit"
	return
}
