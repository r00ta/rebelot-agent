package agent

import "testing"

func encodeLinuxDevice(major, minor uint64) uint64 {
	return (major << 8) | (minor & 0xff) | (minor&0xffffff00)<<12
}

func TestLinuxDeviceDecoding(t *testing.T) {
	for _, pair := range []struct{ major, minor uint64 }{{1, 3}, {1, 5}, {7, 0}, {8, 1}, {253, 17}, {259, 42}} {
		encoded := encodeLinuxDevice(pair.major, pair.minor)
		if got := linuxDeviceMajor(encoded); got != pair.major {
			t.Errorf("major(%d:%d) = %d, want %d", pair.major, pair.minor, got, pair.major)
		}
		if got := linuxDeviceMinor(encoded); got != pair.minor {
			t.Errorf("minor(%d:%d) = %d, want %d", pair.major, pair.minor, got, pair.minor)
		}
	}
}
