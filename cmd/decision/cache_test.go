package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"authzlab/internal/policy"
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
