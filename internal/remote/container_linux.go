package remote

import (
	"encoding/binary"
	"strings"
	"syscall"
)

const (
	iflaLinkInfo = 18
	iflaInfoKind = 1
	nlaFlags     = 0xC000 // the kernel may mark nested or big-endian values
)

// containerInterfaces names the interfaces that are one end of a virtual cable
// to the host, as Docker, Podman and the usual Kubernetes networks set them up.
// With host networking, macvlan or ipvlan a container has the host's or its own
// address on the home network, and those are other kinds.
func containerInterfaces() map[string]bool {
	raw, err := syscall.NetlinkRIB(syscall.RTM_GETLINK, syscall.AF_UNSPEC)
	if err != nil {
		return nil
	}
	messages, err := syscall.ParseNetlinkMessage(raw)
	if err != nil {
		return nil
	}
	found := map[string]bool{}
	for i := range messages {
		if messages[i].Header.Type != syscall.RTM_NEWLINK {
			continue
		}
		attrs, err := syscall.ParseNetlinkRouteAttr(&messages[i])
		if err != nil {
			continue
		}
		var name, kind string
		for _, attr := range attrs {
			switch attr.Attr.Type &^ nlaFlags {
			case syscall.IFLA_IFNAME:
				name = strings.TrimRight(string(attr.Value), "\x00")
			case iflaLinkInfo:
				kind = linkKind(attr.Value)
			}
		}
		if kind == "veth" || kind == "netkit" {
			found[name] = true
		}
	}
	return found
}

// linkKind reads IFLA_INFO_KIND from the attributes nested in IFLA_LINKINFO.
func linkKind(b []byte) string {
	for len(b) >= syscall.SizeofRtAttr {
		size := int(binary.NativeEndian.Uint16(b))
		if size < syscall.SizeofRtAttr || size > len(b) {
			return ""
		}
		if binary.NativeEndian.Uint16(b[2:])&^nlaFlags == iflaInfoKind {
			return strings.TrimRight(string(b[syscall.SizeofRtAttr:size]), "\x00")
		}
		b = b[min((size+3)&^3, len(b)):]
	}
	return ""
}
