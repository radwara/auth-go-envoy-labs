package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"authzlab/internal/policy"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func TestPolicyCacheLifecycle(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(100, 0)
	match := policy.Match{Subject: "alice", Action: "read", Resource: "document"}
	loadErr := errors.New("database unavailable")
	effects := map[policy.Match]string(nil)
	cache := &policyCache{
		now: func() time.Time { return now },
		load: func(context.Context) (map[policy.Match]string, error) {
			return effects, loadErr
		},
	}
	assertLookup := func(want string, wantErr error) {
		t.Helper()
		effect, err := cache.lookup(ctx, match)
		if effect != want || !errors.Is(err, wantErr) {
			t.Fatalf("lookup = (%q, %v), want (%q, %v)", effect, err, want, wantErr)
		}
	}

	if err := cache.refresh(ctx); !errors.Is(err, loadErr) {
		t.Fatalf("initial refresh = %v, want %v", err, loadErr)
	}
	assertLookup("", errSnapshotUnavailable)

	effects, loadErr = map[policy.Match]string{match: "allow"}, nil
	if err := cache.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	assertLookup("allow", nil)

	now = now.Add(refreshInterval)
	effects = map[policy.Match]string{match: "deny"}
	if err := cache.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	assertLookup("deny", nil)

	now = now.Add(maxSnapshotAge - time.Nanosecond)
	effects, loadErr = nil, errors.New("database unavailable again")
	if err := cache.refresh(ctx); !errors.Is(err, loadErr) {
		t.Fatalf("failed refresh = %v, want %v", err, loadErr)
	}
	assertLookup("deny", nil)
	now = now.Add(time.Nanosecond)
	assertLookup("", errSnapshotUnavailable)

	loadErr = nil
	if err := cache.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	assertLookup("", nil)
}

func TestScheduledRefreshAndReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		match := policy.Match{Subject: "alice", Action: "read", Resource: "document"}
		var deny, failing atomic.Bool
		cache := &policyCache{
			now: time.Now,
			load: func(context.Context) (map[policy.Match]string, error) {
				if failing.Load() {
					return nil, errors.New("database unavailable")
				}
				effect := "allow"
				if deny.Load() {
					effect = "deny"
				}
				return map[policy.Match]string{match: effect}, nil
			},
		}
		if err := cache.refresh(ctx); err != nil {
			t.Fatal(err)
		}
		probe := health.NewServer()
		go cache.run(ctx)
		go cache.reportReadiness(ctx, probe)
		synctest.Wait()

		assertState := func(wantEffect string, wantStatus healthpb.HealthCheckResponse_ServingStatus) {
			t.Helper()
			response, err := probe.Check(ctx, &healthpb.HealthCheckRequest{})
			if err != nil || response.GetStatus() != wantStatus {
				t.Fatalf("readiness = (%v, %v), want %v", response, err, wantStatus)
			}
			got, err := cache.lookup(ctx, match)
			if got != wantEffect || (wantStatus == healthpb.HealthCheckResponse_SERVING && err != nil) ||
				(wantStatus == healthpb.HealthCheckResponse_NOT_SERVING && !errors.Is(err, errSnapshotUnavailable)) {
				t.Fatalf("lookup = (%q, %v), want %q at %v", got, err, wantEffect, wantStatus)
			}
		}

		assertState("allow", healthpb.HealthCheckResponse_SERVING)
		deny.Store(true)
		time.Sleep(refreshInterval - time.Second)
		synctest.Wait()
		assertState("allow", healthpb.HealthCheckResponse_SERVING)

		time.Sleep(time.Second)
		synctest.Wait()
		assertState("deny", healthpb.HealthCheckResponse_SERVING)

		failing.Store(true)
		time.Sleep(maxSnapshotAge - time.Second)
		synctest.Wait()
		assertState("deny", healthpb.HealthCheckResponse_SERVING)

		time.Sleep(time.Second)
		synctest.Wait()
		assertState("", healthpb.HealthCheckResponse_NOT_SERVING)

		failing.Store(false)
		time.Sleep(3*refreshInterval - maxSnapshotAge + time.Second)
		synctest.Wait()
		assertState("deny", healthpb.HealthCheckResponse_SERVING)
	})
}
