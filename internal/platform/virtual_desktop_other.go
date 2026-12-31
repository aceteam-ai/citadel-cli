//go:build !linux

package platform

import "fmt"

type VirtualDesktop struct{}

func NewVirtualDesktop() *VirtualDesktop       { return &VirtualDesktop{} }
func DesktopDisplayActive() bool               { return true }
func (v *VirtualDesktop) Start(port int) error { return fmt.Errorf("virtual desktop requires Linux") }
func (v *VirtualDesktop) Stop()                {}
