package service

import (
	"fmt"
	"time"
)

// This file holds the platform-independent half of the Windows service
// support (citadel-cli#1579): the control loop that turns Service Control
// Manager requests into the worker's graceful shutdown, and the install-time
// wait for the service to reach RUNNING. scm_windows.go adapts them to
// golang.org/x/sys/windows/svc; keeping the logic here lets it be tested on
// every platform.

// scmRequest is a Service Control Manager request, reduced to what the loop
// acts on.
type scmRequest int

const (
	scmInterrogate scmRequest = iota
	scmStop                   // Stop or Shutdown
)

// scmState is the state the loop reports back to the SCM.
type scmState int

const (
	scmStartPending scmState = iota
	scmRunning
	scmStopPending
)

// serviceLoop runs the worker under the SCM. It reports StartPending, starts
// run, reports Running, and answers requests until run returns, whose exit
// code it returns. The first Stop reports StopPending and calls stop, which
// must begin the same graceful shutdown SIGTERM does; later Stops are ignored
// so the shutdown is not restarted. Interrogate repeats the current state.
func serviceLoop(requests <-chan scmRequest, run func() int, stop func(), report func(scmState)) int {
	report(scmStartPending)
	done := make(chan int, 1)
	go func() { done <- run() }()
	state := scmRunning
	report(state)
	for {
		select {
		case code := <-done:
			return code
		case r, ok := <-requests:
			if !ok {
				requests = nil
				continue
			}
			switch r {
			case scmInterrogate:
				report(state)
			case scmStop:
				if state == scmStopPending {
					continue
				}
				state = scmStopPending
				report(state)
				stop()
			}
		}
	}
}

// raiseUntilDelivered calls raise until it reaches at least one listener, or
// done closes. A Stop that arrives while the worker is still starting, before
// it waits for a shutdown signal, is therefore delivered once it does rather
// than lost, which would leave the service stuck in STOP_PENDING.
func raiseUntilDelivered(raise func() int, done <-chan struct{}, interval time.Duration) {
	for raise() == 0 {
		select {
		case <-done:
			return
		case <-time.After(interval):
		}
	}
}

// waitForRunning polls query until the service reports running, or fails once
// timeout has passed. Install uses it so a service that cannot start (the
// error 1053 class) is an install failure rather than a silent success.
func waitForRunning(query func() (*ServiceStatus, error), timeout, poll time.Duration, now func() time.Time, sleep func(time.Duration)) error {
	deadline := now().Add(timeout)
	var lastErr error
	for {
		st, err := query()
		if err == nil && st != nil && st.Running {
			return nil
		}
		lastErr = err
		if !now().Before(deadline) {
			break
		}
		sleep(poll)
	}
	if lastErr != nil {
		return fmt.Errorf("service did not reach RUNNING within %s: %w", timeout, lastErr)
	}
	return fmt.Errorf("service did not reach RUNNING within %s", timeout)
}
