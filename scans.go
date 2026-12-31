package main

import (
	"context"
	"sync"
	"time"
)

// The host waits 10 seconds for an answer to a request on a module's routes,
// and storage.list reads the whole folder again for every page of 1,000
// entries. A folder with tens of thousands of files takes longer than that. So
// a scan runs apart from the request: the request waits scanWait for it, then
// answers "pending", and the page asks again.
const (
	scanLimit   = 10 * time.Minute
	scanKept    = 5 * time.Minute
	failureKept = 30 * time.Second
	scanWorkers = 4
)

// scanWait is how long a request waits for its scans; a test shortens it.
var scanWait = 6 * time.Second

type scanJob struct {
	done  chan struct{}
	value any
	// ok is false for a result that failed; it is not held as long.
	ok bool
	at time.Time
}

func (j *scanJob) stale() bool {
	if !j.finished() {
		return false
	}

	kept := failureKept
	if j.ok {
		kept = scanKept
	}

	return time.Since(j.at) > kept
}

// scans holds the running and the last finished scans. A key names the person
// a scan runs for, so nobody is answered with what was listed for another.
type scans struct {
	mu   sync.Mutex
	jobs map[string]*scanJob
	wg   sync.WaitGroup
}

// start returns the scan under key, starting one when there is none, the last
// one is too old, or fresh asks for a new one. A scan that still runs is never
// started a second time, so asking again and again cannot pile up work.
func (s *scans) start(ctx context.Context, key string, fresh bool, work func(context.Context) (any, bool)) *scanJob {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.jobs == nil {
		s.jobs = map[string]*scanJob{}
	}

	for other, job := range s.jobs {
		if job.stale() {
			delete(s.jobs, other)
		}
	}

	if job, ok := s.jobs[key]; ok && (!fresh || !job.finished()) {
		return job
	}

	job := &scanJob{done: make(chan struct{})}
	s.jobs[key] = job

	s.wg.Add(1)

	go func() {
		defer s.wg.Done()
		defer close(job.done)

		limited, cancel := context.WithTimeout(ctx, scanLimit)
		defer cancel()

		job.value, job.ok = work(limited)
		job.at = time.Now()
	}()

	return job
}

// wait answers the result of job, or false when it still runs as until ends.
func (j *scanJob) wait(until context.Context) (any, bool) {
	if !j.finished() {
		select {
		case <-j.done:
		case <-until.Done():
			return nil, false
		}
	}

	return j.value, j.value != nil
}

// forget drops every scan, as what they listed may be gone.
func (s *scans) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()

	clear(s.jobs)
}

func (j *scanJob) finished() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}
