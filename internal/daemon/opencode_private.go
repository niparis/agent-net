package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
)

// openCodeWaitLimit bounds how long a worker start or continue waits for its
// private OpenCode server. OpenCode loads a large session before it answers,
// so the wait watches the process instead of using the short start timeout.
const openCodeWaitLimit = 10 * time.Minute

// openCodeWaitContext gives an OpenCode start or continue wait its generous
// limit. A cancel of ctx ends the wait, but a shorter deadline does not: the
// configured StartTimeout is for harnesses that start quickly.
func openCodeWaitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), openCodeWaitLimit)
	if err := ctx.Err(); err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			cancel()
		}
		return wait, cancel
	}
	stop := context.AfterFunc(ctx, func() {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			cancel()
		}
	})
	return wait, func() {
		stop()
		cancel()
	}
}

// openCodeReadyWait is how long the plugin may take to register after the
// project loads. It keeps the configured start timeout, with a full window of
// its own because the project load may use most of the caller's deadline. A
// caller with no deadline gets the generous limit.
func (d *Daemon) openCodeReadyWait(ctx context.Context, w *worker) time.Duration {
	if _, ok := ctx.Deadline(); !ok {
		return openCodeWaitLimit
	}
	if s := d.workerSettings(w.project).StartTimeout; s > 0 {
		return s
	}
	return openCodeWaitLimit
}

// openCodeServe describes one private `opencode serve`: a worker's, or a
// role's (the CTO). serveOpenCodePrivate is the one place that picks a port,
// retries a lost port race, and waits until the server answers. What differs
// is who owns the process, so the caller gives that as functions.
type openCodeServe struct {
	// label starts the error text: "opencode serve" or "CTO OpenCode".
	label, password string
	// spawn starts the process on port and records it. It returns the base URL,
	// the version known so far and the route identity of this attempt.
	spawn func(attempt, port int) (base, version, identity string, err error)
	// setVersion records the version the server reported.
	setVersion func(string)
	// gone says the process of the last spawn has exited.
	gone func() bool
	// kill stops the process and its group. The reason is for the log.
	kill func(reason string)
	// ready checks the server before it is used. An error stops it.
	ready func(info []byte) error
}

func (d *Daemon) serveOpenCodePrivate(ctx context.Context, s openCodeServe) (opencodeAPI, error) {
	// A child can lose the race for an ephemeral port after it is selected.
	// Retry when it exits during startup, choosing a new port each time.
	for attempt := 0; attempt < 3; attempt++ {
		port, err := d.workerFreePort()
		if err != nil {
			return nil, err
		}
		base, version, identity, err := s.spawn(attempt, port)
		if err != nil {
			return nil, err
		}
		api := openCodeWorkerAPIWithTimeout(ctx, base, s.password, openCodeWaitLimit)
	wait:
		for {
			if routes, routeErr := d.discoverOpenCodeRoutes(ctx, base, s.password, version, identity); routeErr == nil {
				infoPath, pathErr := routes.Path(opencodeapi.Info, "")
				if pathErr != nil {
					s.kill("startup_failure")
					return nil, pathErr
				}
				if info, code, infoErr := api(opencodeapi.Info.Method(), infoPath, nil); infoErr == nil && code == http.StatusOK {
					if v := parseOpenCodeInfoVersion(info); v != "" {
						s.setVersion(v)
					}
					if s.ready != nil {
						if err := s.ready(info); err != nil {
							s.kill("startup_failure")
							return nil, err
						}
					}
					return api, nil
				}
			}
			select {
			case <-ctx.Done():
				s.kill("startup_timeout")
				return nil, fmt.Errorf("%s did not start in time", s.label)
			case <-time.After(100 * time.Millisecond):
			}
			if s.gone() {
				s.kill("crash")
				break wait
			}
		}
	}
	return nil, errors.New(s.label + " exited at start")
}

func portURL(port int) string { return "http://127.0.0.1:" + strconv.Itoa(port) }
