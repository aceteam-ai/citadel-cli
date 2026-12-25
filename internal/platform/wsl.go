package platform

// DecodeWindowsOutput is shared by Docker Desktop checks and WSL provisioning.
func DecodeWindowsOutput(data []byte) string { return decodeWindowsOutput(data) }

func HasWSL2() bool { return (&WindowsDockerManager{}).hasWSL2() }

func WSLStatus() string { return (&WindowsDockerManager{}).getWSLStatus() }
