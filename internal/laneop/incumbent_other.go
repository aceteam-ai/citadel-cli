//go:build !linux

package laneop

func NewIncumbentDead() func(BoundIdentity) bool { return func(BoundIdentity) bool { return false } }
