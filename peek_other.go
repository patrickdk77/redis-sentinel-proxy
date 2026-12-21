//go:build !unix || aix

package main

import "net"

func alive(c *net.TCPConn) bool {
	return true
}
