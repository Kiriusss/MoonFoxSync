package engine

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func directRoute(ctx context.Context, iface *net.Interface, ip net.IP) bool {
	name := iface.Name

	if _, e := os.Stat(filepath.Join("/sys/class/net", name, "device")); e != nil {
		return false
	}
	raw, e := exec.CommandContext(ctx, "ip", "-4", "route", "get", ip.String()).Output()
	if e != nil {
		return false
	}
	fields := strings.Fields(string(raw))
	matched := false
	for i, f := range fields {
		if f == "via" {
			return false
		}
		if f == "dev" && i+1 < len(fields) && fields[i+1] == name {
			matched = true
		}
	}
	return matched
}
