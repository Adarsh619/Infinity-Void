package main

import "testing"

func TestListenPolicy(t *testing.T) {
	for _, tc := range []struct {
		addr, cert, key string
		plaintext, ok   bool
	}{
		{addr: "127.0.0.1:0", ok: true},
		{addr: "[::1]:0", ok: true},
		{addr: "localhost:0", ok: true},
		{addr: ":8090"},
		{addr: "0.0.0.0:8090"},
		{addr: "[::]:8090"},
		{addr: "10.0.0.5:8090"},
		{addr: "localhost.example.com:8090"},
		{addr: "8090"}, // no port
		{addr: ""},
		{addr: ":8090", plaintext: true, ok: true},
		{addr: ":8090", cert: "c.pem", key: "k.pem", ok: true},
		{addr: ":8090", cert: "c.pem"},
		{addr: ":8090", key: "k.pem"},
		{addr: "127.0.0.1:0", cert: "c.pem"}, // half a TLS setup is a mistake anywhere
		{addr: ":8090", cert: "c.pem", plaintext: true},
	} {
		if err := checkListen(tc.addr, tc.cert, tc.key, tc.plaintext); (err == nil) != tc.ok {
			t.Errorf("%+v: err = %v", tc, err)
		}
	}
}
