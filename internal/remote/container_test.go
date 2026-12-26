package remote

import (
	"net"
	"os"
	"testing"
)

func TestOnlyContainerAddresses(t *testing.T) {
	addrs := []InterfaceAddr{
		{Interface: "eth0", IP: net.ParseIP("10.42.3.33")},
		{Interface: "eth1", IP: net.ParseIP("192.168.1.10")},
	}
	pod := BuildConnections(BuildOptions{LAN: []net.IP{net.ParseIP("10.42.3.33")}, CertHash: "abc"})
	for _, tc := range []struct {
		name string
		more BuildOptions
		want bool
	}{
		{"only the pod", BuildOptions{}, true},
		{"the host added", BuildOptions{CustomURLs: []string{"http://192.168.1.5:32400"}}, false},
		{"another network card", BuildOptions{LAN: []net.IP{net.ParseIP("192.168.1.10")}}, false},
		{"a public address", BuildOptions{WAN: net.ParseIP("203.0.113.7")}, false},
	} {
		connections := pod
		if !tc.want {
			connections = append(connections[:len(connections):len(connections)], BuildConnections(tc.more)...)
		}
		if got := onlyOn(connections, addrs, map[string]bool{"eth0": true}); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	if onlyOn(pod, addrs, nil) {
		t.Error("an ordinary network card counts as a container's")
	}
}

// Set ETHER_TEST_CONTAINER_NETWORK to true or false to check a real container.
func TestThisContainerNetwork(t *testing.T) {
	want, ok := os.LookupEnv("ETHER_TEST_CONTAINER_NETWORK")
	if !ok {
		t.Skip("not in a container prepared for this")
	}
	ips, err := LANIPs(LANOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := ContainerOnly(BuildConnections(BuildOptions{LAN: ips})); got != (want == "true") {
		t.Errorf("%v: %v, want %s", ips, got, want)
	}
}
