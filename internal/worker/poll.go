package worker

import (
	"context"
	"log"
	"sync"
	"time"

	decision "authzlab/api/decision/v1"
)

type queue interface {
	claim(context.Context, int) ([]claim, error)
	finish(context.Context, claim, Result, error) error
}

func Run(ctx context.Context, store Store, check func(context.Context, Input) (*decision.CheckResponse, error)) {
	run(ctx, store, check)
}

func run(ctx context.Context, store queue, check func(context.Context, Input) (*decision.CheckResponse, error)) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var workers sync.WaitGroup
	defer workers.Wait()
	active := make(chan struct{}, workerCount)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			capacity := cap(active) - len(active)
			if capacity == 0 {
				continue
			}
			pollCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			jobs, err := store.claim(pollCtx, capacity)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("claim jobs: %v", err)
				}
				continue
			}
			for _, job := range jobs {
				active <- struct{}{}
				workers.Go(func() {
					defer func() { <-active }()
					// Allow claimed checks to finish during graceful shutdown.
					checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
					response, checkErr := check(checkCtx, job.input)
					cancel()
					result := Result{Allowed: response.GetAllowed(), Reason: response.GetReason(), Replica: response.GetReplica()}
					finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
					defer cancel()
					if err := store.finish(finishCtx, job, result, checkErr); err != nil {
						log.Printf("finish job %d: %v", job.id, err)
					}
				})
			}
		}
	}
}
