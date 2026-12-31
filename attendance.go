package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/storageapi"
)

// Prusa Connect lets a module start a call in a person's name only while a
// request of that person is open. A scan outlives the request that started it,
// so each of its calls waits for the next one: the page asks again as long as
// the scan runs. Nobody waiting means nothing is listed, and after
// unattendedFor the scan gives up.

// unattendedFor is how long a call waits for a request of its person.
var unattendedFor = 30 * time.Second

var errUnattended = errors.New("nobody is waiting for the scan any more")

// deniedTries is how often a call is made again when the request it counted on
// ended on the way to the server.
const deniedTries = 3

type attendance struct {
	mu   sync.Mutex
	open map[string]int
	// came is closed, and replaced, whenever a request arrives.
	came chan struct{}
	// calls bounds how many calls of all scans run at once.
	calls chan struct{}
}

func (a *attendance) init() {
	if a.open == nil {
		a.open = map[string]int{}
		a.came = make(chan struct{})
		a.calls = make(chan struct{}, scanWorkers)
	}
}

// enter records a request of person; the returned function ends it.
func (a *attendance) enter(person string) func() {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.init()
	a.open[person]++
	close(a.came)
	a.came = make(chan struct{})

	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()

		a.open[person]--
		if a.open[person] == 0 {
			delete(a.open, person)
		}
	}
}

// await returns once a request of person is open. The module's own calls
// (person empty) need none.
func (a *attendance) await(ctx context.Context, person string) error {
	given := time.NewTimer(unattendedFor)
	defer given.Stop()

	for {
		a.mu.Lock()
		a.init()
		here, came := person == "" || a.open[person] > 0, a.came
		a.mu.Unlock()

		if here {
			return nil
		}

		select {
		case <-came:
		case <-given.C:
			return errUnattended
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// attended makes call while a request of person is open. denied tells the
// server's refusal from any other error.
func attended[T any](ctx context.Context, a *attendance, person string, denied error, call func() (T, error)) (T, error) {
	var (
		out T
		err error
	)

	for range deniedTries {
		if err = a.claim(ctx, person); err != nil {
			return out, err
		}

		out, err = call()
		<-a.calls

		if !errors.Is(err, denied) {
			break
		}
	}

	return out, err
}

// claim takes one of the places for a call once a request of person is open.
// A place is never held while waiting for one, so a scan nobody waits for
// does not hold up another person's.
func (a *attendance) claim(ctx context.Context, person string) error {
	for {
		if err := a.await(ctx, person); err != nil {
			return err
		}

		select {
		case a.calls <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}

		// The wait for a free place may have outlasted the request.
		if a.here(person) {
			return nil
		}

		<-a.calls
	}
}

func (a *attendance) here(person string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return person == "" || a.open[person] > 0
}

type attendedFiles struct {
	files lister
	at    *attendance
}

func (f attendedFiles) List(ctx context.Context, params storageapi.ListParams) (storageapi.Listing, error) {
	return attended(ctx, f.at, params.Principal, storageapi.ErrDenied, func() (storageapi.Listing, error) {
		return f.files.List(ctx, params)
	})
}

type attendedPrinters struct {
	devices
	at *attendance
}

func (p attendedPrinters) Get(ctx context.Context, params deviceapi.GetParams) (deviceapi.Device, error) {
	return attended(ctx, p.at, params.Principal, deviceapi.ErrDenied, func() (deviceapi.Device, error) {
		return p.devices.Get(ctx, params)
	})
}

func (p attendedPrinters) Jobs(ctx context.Context, params deviceapi.JobsParams) (deviceapi.Jobs, error) {
	return attended(ctx, p.at, params.Principal, deviceapi.ErrDenied, func() (deviceapi.Jobs, error) {
		return p.devices.Jobs(ctx, params)
	})
}

func (p attendedPrinters) Files(ctx context.Context, params deviceapi.FilesParams) (deviceapi.Listing, error) {
	return attended(ctx, p.at, params.Principal, deviceapi.ErrDenied, func() (deviceapi.Listing, error) {
		return p.devices.Files(ctx, params)
	})
}
