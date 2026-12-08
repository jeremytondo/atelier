package tailscale

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The Serve commands are built here, the same on Linux and macOS, so every
// caller exposes and removes a port the same way. They only ever name the
// port they're given: Atelier points :7297 at Rex's socket on Linux, and
// turns off an old :8443 that pointed at its own serve.sock, from before it
// listened on the tailnet itself; it never touches :443 (T3 Code).

// UnixTarget is how Tailscale Serve names a Unix socket it proxies to.
func UnixTarget(socketPath string) string {
	return "unix:" + socketPath
}

// ServeArgs are tailscale's arguments to proxy HTTPS on port to the Unix
// socket at socketPath, in the background and without prompting.
func ServeArgs(port, socketPath string) []string {
	return []string{"serve", "--bg", "--yes", "--https=" + port, UnixTarget(socketPath)}
}

// ServeOffArgs are tailscale's arguments to stop serving HTTPS on port.
func ServeOffArgs(port string) []string {
	return []string{"serve", "--https=" + port, "off"}
}

// ServeStatusArgs are tailscale's arguments to print the Serve config as
// JSON. Any user can ask.
func ServeStatusArgs() []string {
	return []string{"serve", "status", "--json"}
}

// ServeConfig is the part of `tailscale serve status --json` Atelier reads.
type ServeConfig struct {
	// TCP maps ports, in decimal, to what's served on them.
	TCP map[string]TCPPort
	// Web maps host:port to the HTTP handlers served there.
	Web map[string]WebServer
}

// TCPPort is a port Serve listens on: for HTTPS or HTTP, with the Web
// handlers, or forwarding raw TCP.
type TCPPort struct {
	HTTPS      bool
	HTTP       bool
	TCPForward string
}

// WebServer is the HTTP handlers on one host:port.
type WebServer struct {
	// Handlers maps URL paths to their handlers.
	Handlers map[string]Handler
}

// Handler is what Serve does with requests for a path.
type Handler struct {
	// Proxy is the backend, such as http://127.0.0.1:3000 or
	// unix:/path/to.sock.
	Proxy string
}

// ParseServeConfig reads the output of `tailscale serve status --json`,
// which is empty or {} when nothing is served.
func ParseServeConfig(data []byte) (ServeConfig, error) {
	var config ServeConfig
	if len(strings.TrimSpace(string(data))) == 0 {
		return config, nil
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return ServeConfig{}, fmt.Errorf("reading tailscale serve status: %w", err)
	}
	return config, nil
}

// Proxy returns the backend HTTPS requests to / on port go to, and false
// when Serve doesn't serve HTTPS there.
func (c ServeConfig) Proxy(port string) (string, bool) {
	if tcp, ok := c.TCP[port]; ok && !tcp.HTTPS {
		return "", false
	}
	for hostPort, web := range c.Web {
		if !strings.HasSuffix(hostPort, ":"+port) {
			continue
		}
		if handler, ok := web.Handlers["/"]; ok && handler.Proxy != "" {
			return handler.Proxy, true
		}
	}
	return "", false
}

// PortUse is everything Serve does with one port.
type PortUse struct {
	// Served is whether Serve takes the port at all.
	Served bool
	// HTTPSOnly is whether it serves only HTTPS there, by path.
	HTTPSOnly bool
	// Handlers maps the paths served there, on any host, to their backend,
	// which is empty for a handler that isn't a proxy.
	Handlers map[string]string
}

// Use is what Serve does with port.
func (c ServeConfig) Use(port string) PortUse {
	tcp, ok := c.TCP[port]
	use := PortUse{Served: ok, HTTPSOnly: ok && tcp.HTTPS && !tcp.HTTP && tcp.TCPForward == "", Handlers: map[string]string{}}
	for hostPort, web := range c.Web {
		if !strings.HasSuffix(hostPort, ":"+port) {
			continue
		}
		use.Served = true
		for path, handler := range web.Handlers {
			use.Handlers[path] = handler.Proxy
		}
	}
	return use
}

// String describes the port's use, as for an error: its handlers by path,
// or how it's served otherwise.
func (u PortUse) String() string {
	var parts []string
	for _, path := range slices.Sorted(maps.Keys(u.Handlers)) {
		target := u.Handlers[path]
		if target == "" {
			target = "a handler that isn't a proxy"
		}
		parts = append(parts, path+" -> "+target)
	}
	if !u.HTTPSOnly {
		parts = append(parts, "a TCP or plain HTTP rule")
	}
	return strings.Join(parts, ", ")
}
