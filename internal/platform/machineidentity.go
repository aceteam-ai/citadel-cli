package platform

import (
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// MachineIdentifiers are the raw identifiers the clone check compares
// (citadel-cli#2432). They are kept apart, unlike GenerateMachineID's single
// hash, because they behave differently when a disk is copied: the OS machine
// id lives on the disk and travels with a clone, while the hardware UUID is
// assigned by the firmware or hypervisor and usually does not.
//
// Any field may be empty when this process cannot read it (on Linux the DMI
// product UUID is readable by root only), so callers must compare only what
// both sides have.
type MachineIdentifiers struct {
	// OSMachineID is /etc/machine-id on Linux and the Cryptography
	// MachineGuid on Windows. Empty on macOS.
	OSMachineID string
	// HardwareUUID is the SMBIOS system UUID (Linux product_uuid, the
	// Windows csproduct UUID) or the macOS IOPlatformUUID.
	HardwareUUID string
	// MACs are the hardware addresses of the physical-looking interfaces.
	MACs []string
}

// ReadMachineIdentifiers reads this machine's identifiers. It never fails:
// an identifier it cannot read is left empty.
func ReadMachineIdentifiers() MachineIdentifiers {
	var ids MachineIdentifiers
	switch runtime.GOOS {
	case "linux":
		ids.OSMachineID = readTrimmed("/etc/machine-id")
		ids.HardwareUUID = readTrimmed("/sys/class/dmi/id/product_uuid")
	case "darwin":
		if v, err := getDarwinMachineUUID(); err == nil {
			ids.HardwareUUID = v
		}
	case "windows":
		ids.OSMachineID = windowsMachineGUID()
		ids.HardwareUUID = windowsSMBIOSUUID()
	}
	if !UsableHardwareUUID(ids.HardwareUUID) {
		ids.HardwareUUID = ""
	}
	ids.MACs = physicalMACs()
	return ids
}

// UsableHardwareUUID reports whether a firmware UUID identifies a machine.
// Firmware that never set one reports all zeros, all Fs, or a placeholder
// whose hex digits are all the same; those would make unrelated machines
// look identical.
func UsableHardwareUUID(v string) bool {
	hex := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(v), "-", ""))
	if len(hex) < 8 {
		return false
	}
	for i := 1; i < len(hex); i++ {
		if hex[i] != hex[0] {
			return hex != "03000200040005000006000700080009"
		}
	}
	return false
}

func readTrimmed(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func windowsMachineGUID() string {
	out, err := exec.Command("reg", "query", `HKLM\SOFTWARE\Microsoft\Cryptography`, "/v", "MachineGuid").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "MachineGuid") {
			if f := strings.Fields(line); len(f) >= 3 {
				return f[len(f)-1]
			}
		}
	}
	return ""
}

func windowsSMBIOSUUID() string {
	out, err := exec.Command("wmic", "csproduct", "get", "UUID").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.EqualFold(line, "UUID") {
			return line
		}
	}
	return ""
}

// physicalMACs lists the hardware addresses of interfaces that look physical:
// not loopback, not a container or mesh tunnel, and not a locally
// administered (randomized or software-assigned) address.
func physicalMACs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || len(iface.HardwareAddr) != 6 {
			continue
		}
		if !PhysicalLookingInterface(iface.Name, iface.HardwareAddr) {
			continue
		}
		out = append(out, iface.HardwareAddr.String())
	}
	return out
}

// PhysicalLookingInterface decides whether an interface's address belongs in
// the machine fingerprint.
func PhysicalLookingInterface(name string, mac net.HardwareAddr) bool {
	if len(mac) == 0 || mac[0]&0x02 != 0 {
		return false
	}
	n := strings.ToLower(name)
	for _, p := range []string{"veth", "docker", "br-", "virbr", "tailscale", "utun", "wg", "cni", "flannel", "podman", "vethernet"} {
		if strings.HasPrefix(n, p) {
			return false
		}
	}
	return true
}
