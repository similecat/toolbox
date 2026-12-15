package llm

import (
	"context"
	"sort"
	"strings"
)

// Client is the high-level interface used by the Agent, Vision, and Scheduler subsystems.
type Client interface {
	ChatCompletion(ctx context.Context, req ChatRequest) (*ChatResponse, error)
	ListModels(ctx context.Context) ([]ModelInfo, error)
	Stats() TransportStats
}

// FleetClient implements Client over Transport.
type FleetClient struct {
	transport *Transport
}

// NewFleetClient creates a FleetClient backed by a P2P-first + Relay-fallback Transport.
func NewFleetClient(tr *Transport) *FleetClient {
	return &FleetClient{transport: tr}
}

// ChatCompletion executes an OpenAI chat completion request.
func (c *FleetClient) ChatCompletion(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	return c.transport.DoChat(ctx, req)
}

// ListModels aggregates deduplicated models across all healthy llm-inference and llm-worker peers.
func (c *FleetClient) ListModels(ctx context.Context) ([]ModelInfo, error) {
	infPeers, infErr := c.transport.Discovery().Discover(ctx, "llm-inference", false)
	wrkPeers, wrkErr := c.transport.Discovery().Discover(ctx, "llm-worker", false)
	if infErr != nil && wrkErr != nil {
		return nil, infErr
	}

	seen := make(map[string]ModelInfo)
	for _, p := range infPeers {
		for _, m := range p.Models() {
			key := strings.ToLower(m.Name)
			if _, ok := seen[key]; !ok {
				seen[key] = m
			}
		}
	}
	for _, p := range wrkPeers {
		for _, m := range p.Models() {
			key := strings.ToLower(m.Name)
			if _, ok := seen[key]; !ok {
				seen[key] = m
			}
		}
	}

	out := make([]ModelInfo, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Stats returns transport telemetry.
func (c *FleetClient) Stats() TransportStats {
	return c.transport.Stats()
}
