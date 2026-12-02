package main

import (
	"context"
	"errors"
	"log"
	"sync/atomic"
	"time"

	"authzlab/internal/policy"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

const (
	refreshInterval = 2 * time.Minute
	maxSnapshotAge  = 5 * time.Minute
	refreshTimeout  = 10 * time.Second
)

var errSnapshotUnavailable = errors.New("policy snapshot unavailable or stale")

type policySnapshot struct {
	effects  map[policy.Match]string
	loadedAt time.Time
}

type policyCache struct {
	current atomic.Pointer[policySnapshot]
	load    func(context.Context) (map[policy.Match]string, error)
	now     func() time.Time
}

func (c *policyCache) refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	loadedAt := c.now()
	effects, err := c.load(ctx)
	if err != nil {
		return err
	}
	// The loader transfers ownership. The published map is immutable.
	c.current.Store(&policySnapshot{effects: effects, loadedAt: loadedAt})
	return nil
}

func (c *policyCache) lookup(ctx context.Context, match policy.Match) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	snapshot := c.freshSnapshot()
	if snapshot == nil {
		return "", errSnapshotUnavailable
	}
	return snapshot.effects[match], nil
}

func (c *policyCache) run(ctx context.Context) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.refresh(ctx); err != nil && ctx.Err() == nil {
				log.Printf("refresh policy snapshot: %v", err)
			}
		}
	}
}

// freshSnapshot provides the same age rule to decisions and readiness.
func (c *policyCache) freshSnapshot() *policySnapshot {
	snapshot := c.current.Load()
	if snapshot == nil || c.now().Sub(snapshot.loadedAt) >= maxSnapshotAge {
		return nil
	}
	return snapshot
}

func (c *policyCache) reportReadiness(ctx context.Context, probe *health.Server) {
	// Sample independently of refresh so a slow load cannot hold readiness open.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		status := healthpb.HealthCheckResponse_NOT_SERVING
		if c.freshSnapshot() != nil {
			status = healthpb.HealthCheckResponse_SERVING
		}
		probe.SetServingStatus("", status)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
