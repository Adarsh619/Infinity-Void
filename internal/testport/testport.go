// Package testport picks TCP ports for tests that start a whole process.
package testport

import (
	"math/rand/v2"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
)

const first, count = 20000, 12000

var next atomic.Uint32

func init() { next.Store(rand.Uint32N(count)) } // test binaries run in parallel

// Addr returns a free loopback address that no other call in this process
// gets. It stays below the ports the OS hands out by itself (32768 and up on
// Linux): one of those could be taken again before the test listens on it.
func Addr(t testing.TB) string {
	t.Helper()
	for range count {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(first+int(next.Add(1)%count)))
		if ln, err := net.Listen("tcp", addr); err == nil {
			_ = ln.Close()
			return addr
		}
	}
	t.Fatal("no free port")
	return ""
}
