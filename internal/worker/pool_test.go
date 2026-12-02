package worker

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	decision "authzlab/api/decision/v1"
)

type testQueue struct {
	capacities chan int
	finished   chan Result
}

func (q *testQueue) claim(_ context.Context, capacity int) ([]claim, error) {
	q.capacities <- capacity
	jobs := make([]claim, capacity)
	for i := range jobs {
		jobs[i].id = int64(i + 1)
	}
	return jobs, nil
}

func (q *testQueue) finish(_ context.Context, _ claim, result Result, err error) error {
	q.finished <- result
	return err
}

func TestPollClaimsOnlyFreeWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		q := &testQueue{capacities: make(chan int, 4), finished: make(chan Result, 8)}
		release := make(chan struct{})
		done := make(chan struct{})
		defer func() {
			cancel()
			close(release)
			<-done
		}()
		go func() {
			defer close(done)
			run(ctx, q, func(_ context.Context, _ Input) (*decision.CheckResponse, error) {
				<-release
				return &decision.CheckResponse{Reason: "explicit_deny"}, nil
			})
		}()
		synctest.Wait()
		if len(q.capacities) != 0 {
			t.Fatal("polled before the first tick")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(q.capacities) != 1 || <-q.capacities != workerCount {
			t.Fatalf("claim capacities = %v", q.capacities)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(q.capacities) != 0 {
			t.Fatalf("polled with all workers busy: %v", q.capacities)
		}
		release <- struct{}{}
		synctest.Wait()
		if len(q.finished) != 1 {
			t.Fatal("expected one completed job")
		}
		if result := <-q.finished; result.Allowed || result.Reason != "explicit_deny" {
			t.Fatalf("result = %+v", result)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(q.capacities) != 1 || <-q.capacities != 1 {
			t.Fatalf("claim capacities after one completion = %v", q.capacities)
		}
	})
}
