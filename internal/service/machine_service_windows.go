//go:build windows

package service

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// MachineServiceActive reports whether the administrator-installed Windows
// service (LocalSystem) is running or changing state on this PC. It asks for
// query access only, which a standard user has.
func MachineServiceActive() (bool, error) {
	return serviceActive(windowsServiceName)
}

func serviceActive(name string) (bool, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false, fmt.Errorf("open the service manager: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(scm) }()
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false, err
	}
	h, err := windows.OpenService(scm, n, windows.SERVICE_QUERY_STATUS)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open the %s service: %w", name, err)
	}
	defer func() { _ = windows.CloseServiceHandle(h) }()
	var st windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(h, &st); err != nil {
		return false, fmt.Errorf("query the %s service: %w", name, err)
	}
	return st.CurrentState != windows.SERVICE_STOPPED, nil
}
