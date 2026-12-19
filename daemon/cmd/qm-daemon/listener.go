package main

import "net"

// apiEndpoint is the daemon's local API listener: loopback TCP normally, or
// a Windows named pipe when the supervisor launched the daemon inside an
// AppContainer (where outside processes cannot reach loopback TCP).
type apiEndpoint struct {
	ln           net.Listener
	url          string
	pipe         string
	allowedHosts []string
}
