//go:build windows

package lanegateway

func defaultStat(string) (FileInfo, error) { return FileInfo{}, ErrIdentityUnsupport }

func defaultHolderIDs() ([]int, error) { return nil, ErrIdentityUnsupport }
