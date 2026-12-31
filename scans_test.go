package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/storageapi"
)

func finishedWithin(t *testing.T, job *scanJob) any {
	t.Helper()

	until, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	value, ok := job.wait(until)
	if !ok {
		t.Fatal("the scan did not finish")
	}

	return value
}

func TestASlowScanIsPendingAndGoesOnAfterTheRequest(t *testing.T) {
	var s scans

	release := make(chan struct{})
	runs := 0
	work := func(context.Context) (any, bool) {
		runs++
		<-release

		return "done", true
	}

	job := s.start(context.Background(), "a", false, false, work)

	gone, cancel := context.WithCancel(context.Background())
	cancel()

	if _, ok := job.wait(gone); ok {
		t.Fatal("a running scan answered")
	}

	// Asking again, also for a new one, joins the scan that runs.
	if again := s.start(context.Background(), "a", true, false, work); again != job {
		t.Fatal("a second scan was started beside the running one")
	}

	close(release)

	if got := finishedWithin(t, job); got != "done" || runs != 1 {
		t.Fatalf("got %v after %d runs", got, runs)
	}

	if s.start(context.Background(), "a", false, false, work) != job {
		t.Fatal("the finished scan was not kept")
	}

	fresh := s.start(context.Background(), "a", true, false, work)
	if fresh == job {
		t.Fatal("fresh answered the old scan")
	}

	finishedWithin(t, fresh)
}

func TestForgettingDropsFinishedScans(t *testing.T) {
	var s scans

	work := func(context.Context) (any, bool) { return 1, true }

	job := s.start(context.Background(), "a", false, false, work)
	finishedWithin(t, job)
	s.forget()

	next := s.start(context.Background(), "a", false, false, work)
	if next == job {
		t.Fatal("a forgotten scan was answered")
	}

	finishedWithin(t, next)
	s.wg.Wait()
}

// person stands in for the storage as Prusa Connect serves it: a call in a
// person's name is refused while no request of theirs is open.
type whileAsked struct {
	at    *attendance
	calls int
}

func (w *whileAsked) List(_ context.Context, params storageapi.ListParams) (storageapi.Listing, error) {
	w.calls++
	w.at.mu.Lock()
	defer w.at.mu.Unlock()

	if w.at.open[params.Principal] == 0 {
		return storageapi.Listing{}, storageapi.ErrDenied
	}

	return storageapi.Listing{}, nil
}

func TestACallWaitsForARequestOfItsPerson(t *testing.T) {
	at := &attendance{}
	inner := &whileAsked{at: at}
	files := attendedFiles{inner, at}

	at.enter("other")()
	stay := at.enter("other")
	defer stay()

	done := make(chan error)

	go func() {
		_, err := files.List(context.Background(), storageapi.ListParams{Principal: "p"})
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("called without a request of the person: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	leave := at.enter("p")
	defer leave()

	if err := <-done; err != nil || inner.calls != 1 {
		t.Fatalf("err %v after %d calls", err, inner.calls)
	}
}

func TestAnUnattendedScanGivesUp(t *testing.T) {
	old := unattendedFor
	unattendedFor = 10 * time.Millisecond
	defer func() { unattendedFor = old }()

	at := &attendance{}
	inner := &whileAsked{at: at}

	_, err := attendedFiles{inner, at}.List(context.Background(), storageapi.ListParams{Principal: "p"})
	if !errors.Is(err, errUnattended) || inner.calls != 0 {
		t.Fatalf("err %v after %d calls", err, inner.calls)
	}
}

func TestAPlanIsNotHeldOnceAnswered(t *testing.T) {
	var s scans

	work := func(context.Context) (any, bool) { return 1, true }

	job := s.start(context.Background(), "a", false, true, work)
	finishedWithin(t, job)

	if s.start(context.Background(), "a", false, true, work) != job {
		t.Fatal("a poll did not get the finished scan")
	}

	s.answered([]string{"a"})

	next := s.start(context.Background(), "a", false, true, work)
	if next == job {
		t.Fatal("an answered scan was held")
	}

	finishedWithin(t, next)
	s.wg.Wait()
}

func TestARunOfImpossibleSizeIsRefused(t *testing.T) {
	for _, record := range []RunRecord{
		{Rule: "a", Units: maxPlanPaths + 1},
		{Rule: "a", Files: maxWalked + 1},
		{Rule: "a", Freed: maxRecordFreed + 1},
	} {
		if record.clean() == nil {
			t.Fatalf("accepted %+v", record)
		}
	}
}
