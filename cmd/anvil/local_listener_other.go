//go:build !linux

package main

import "net"

// pathOwnerUID is unused where the owner of a socket cannot be read.
func pathOwnerUID(string) (uint32, bool) { return 0, false }

// peerSocketOwner has no kernel table to read here, so the owner of the
// far end is unknown and the listener check lets the connection through.
func peerSocketOwner(net.Conn) (uint32, peerStatus) { return 0, peerUnreadable }
