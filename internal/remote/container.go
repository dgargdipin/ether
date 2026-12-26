package remote

import (
	"net"
	"os"
	"slices"

	"github.com/braedonsaunders/ether/internal/service"
)

// ContainerOnly reports whether every connection is an address of the
// container Ether runs in. Such an address leads nowhere for the apps on the
// home network: the host forwards one of its own ports instead.
func ContainerOnly(connections []Connection) bool {
	if len(connections) == 0 || !service.InContainer() && os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		return false
	}
	addrs, err := LANAddresses(LANOptions{IncludeIPv6: true, IncludeVirtual: true})
	return err == nil && onlyOn(connections, addrs, containerInterfaces())
}

func onlyOn(connections []Connection, addrs []InterfaceAddr, interfaces map[string]bool) bool {
	return !slices.ContainsFunc(connections, func(c Connection) bool {
		ip := net.ParseIP(c.Address)
		return c.Custom || ip == nil || !slices.ContainsFunc(addrs, func(a InterfaceAddr) bool {
			return a.IP.Equal(ip) && interfaces[a.Interface]
		})
	})
}
