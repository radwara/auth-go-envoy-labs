package worker

import "authzlab/internal/policy"

type Input = policy.Match

type Result struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"`
	Replica string `json:"replica"`
}

type Job struct {
	ID     uint64  `json:"id"`
	Status string  `json:"status"`
	Input  Input   `json:"input"`
	Result *Result `json:"result,omitempty"`
	Error  string  `json:"error,omitempty"`
}

const (
	workerCount    = 4
	maxOutstanding = workerCount + 16
	maxAttempts    = 3
)
