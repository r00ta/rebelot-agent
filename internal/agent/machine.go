package agent

import (
	"net"
	"os"
	"strings"
)

func collectMachineFacts() MachineFacts {
	hostname, _ := os.Hostname()
	bootID := readFirstLine("/proc/sys/kernel/random/boot_id")
	return MachineFacts{
		Hostname:   hostname,
		BootID:     bootID,
		SMBIOSUUID: readFirstLine("/sys/class/dmi/id/product_uuid"),
		Serial:     readFirstLine("/sys/class/dmi/id/product_serial"),

		MACAddresses: collectMACAddresses(),
	}
}

func collectMACAddresses() []string {
	var addresses []string
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		if len(iface.HardwareAddr) == 0 {
			continue
		}
		addresses = append(addresses, iface.HardwareAddr.String())
	}
	return addresses
}

func readFirstLine(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	value, _, _ := strings.Cut(string(data), "\n")
	return strings.TrimSpace(value)
}
