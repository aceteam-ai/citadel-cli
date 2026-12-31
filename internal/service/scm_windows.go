//go:build windows

package service

import (
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/stopsignal"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"golang.org/x/sys/windows/svc"
)

// scmStopWaitHint is how long the SCM is told a stop may take. It covers the
// worker's graceful shutdown, which force-exits after its own grace period.
const scmStopWaitHint = 30 * time.Second

// RunAsWindowsService runs run under the Service Control Manager when the SCM
// started this process (citadel-cli#1579). It returns handled=false, and runs
// nothing, for any other launch. Under the SCM a Stop or Shutdown request is
// raised as SIGTERM through stopsignal, so the worker takes its usual graceful
// shutdown path, and the update restart exits for the SCM to relaunch rather
// than spawning a detached copy.
func RunAsWindowsService(run func() int) (handled bool, exitCode int) {
	isService, err := svc.IsWindowsService()
	if err != nil || !isService {
		return false, 0
	}
	update.SetServiceControlManaged(true)
	h := &scmHandler{run: run}
	if err := svc.Run(windowsServiceName, h); err != nil {
		return true, 1
	}
	return true, h.code
}

type scmHandler struct {
	run  func() int
	code int
}

func (h *scmHandler) Execute(_ []string, r <-chan svc.ChangeRequest, s chan<- svc.Status) (bool, uint32) {
	requests := make(chan scmRequest)
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		for {
			select {
			case <-quit:
				return
			case c, ok := <-r:
				if !ok {
					close(requests)
					return
				}
				var req scmRequest
				switch c.Cmd {
				case svc.Interrogate:
					req = scmInterrogate
				case svc.Stop, svc.Shutdown:
					req = scmStop
				default:
					continue
				}
				select {
				case requests <- req:
				case <-quit:
					return
				}
			}
		}
	}()

	report := func(st scmState) {
		switch st {
		case scmStartPending:
			s <- svc.Status{State: svc.StartPending}
		case scmRunning:
			s <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
		case scmStopPending:
			s <- svc.Status{State: svc.StopPending, WaitHint: uint32(scmStopWaitHint / time.Millisecond)}
		}
	}
	stop := func() { go raiseUntilDelivered(stopsignal.Raise, quit, 500*time.Millisecond) }
	h.code = serviceLoop(requests, h.run, stop, report)
	if h.code != 0 {
		// A service-specific non-zero exit is a failure to the SCM, so with
		// the failure flag set its recovery action restarts the service.
		return true, uint32(h.code)
	}
	return false, 0
}
