package platform

import (
	"net"
	"testing"
)

func TestUsableHardwareUUID(t *testing.T) {
	for v, want := range map[string]bool{
		"":                                     false,
		"00000000-0000-0000-0000-000000000000": false,
		"FFFFFFFF-FFFF-FFFF-FFFF-FFFFFFFFFFFF": false,
		"03000200-0400-0500-0006-000700080009": false,
		"4c4c4544-0042-3510-8051-b4c04f4e4b32": true,
	} {
		if got := UsableHardwareUUID(v); got != want {
			t.Errorf("UsableHardwareUUID(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestPhysicalLookingInterface(t *testing.T) {
	global := net.HardwareAddr{0x52 &^ 0x02, 0x54, 0, 1, 2, 3}
	local := net.HardwareAddr{0x02, 0x42, 0, 1, 2, 3}
	cases := []struct {
		name string
		mac  net.HardwareAddr
		want bool
	}{
		{"eth0", global, true},
		{"Ethernet", global, true},
		{"eth0", local, false},
		{"docker0", global, false},
		{"veth1234", global, false},
		{"tailscale0", global, false},
		{"vEthernet (WSL)", global, false},
	}
	for _, tc := range cases {
		if got := PhysicalLookingInterface(tc.name, tc.mac); got != tc.want {
			t.Errorf("%s %s = %v, want %v", tc.name, tc.mac, got, tc.want)
		}
	}
}
