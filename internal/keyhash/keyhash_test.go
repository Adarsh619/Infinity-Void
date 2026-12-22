package keyhash

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

var pepper = []byte("0123456789abcdef0123456789abcdef") // 32 bytes

func TestSumVector(t *testing.T) {
	h, err := New(pepper)
	if err != nil {
		t.Fatal(err)
	}
	// Vectors computed independently with Python's hmac module.
	cases := map[string]string{
		"hello":       "db68b47b63c2397eac785025b1c9c2103ae06c28998234a783b3eb6453d1ad70",
		"203.0.113.9": "70cd7caa827b19fb5fb0037e889bcbcc23e6e3cdcc10d403e4f53563aed6ad12",
	}
	for in, want := range cases {
		if got := h.Sum(in); got != want {
			t.Errorf("Sum(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestPepperMatters(t *testing.T) {
	a, _ := New(pepper)
	b, _ := New([]byte("fedcba9876543210fedcba9876543210"))
	if a.Sum("hello") == b.Sum("hello") {
		t.Fatal("different peppers gave the same sum")
	}
}

// New must copy the pepper: later changes to the caller's slice can't alter hashes.
func TestPepperCopied(t *testing.T) {
	p := append([]byte(nil), pepper...)
	h, _ := New(p)
	before := h.Sum("hello")
	p[0] = 'X'
	if h.Sum("hello") != before {
		t.Fatal("hasher shares the caller's pepper slice")
	}
}

func TestShortPepper(t *testing.T) {
	if _, err := New(make([]byte, 31)); err == nil {
		t.Fatal("31-byte pepper: want error")
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("IV_KEY_PEPPER", "")
	_, err := FromEnv()
	if err == nil || !strings.Contains(err.Error(), "IV_KEY_PEPPER") {
		t.Fatalf("empty env: err = %v, want error naming IV_KEY_PEPPER", err)
	}

	secret := "short-secret-value"
	t.Setenv("IV_KEY_PEPPER", secret)
	if _, err := FromEnv(); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("short pepper: err = %v, want error that does not echo the value", err)
	}

	t.Setenv("IV_KEY_PEPPER", string(pepper))
	h, err := FromEnv()
	if err != nil {
		t.Fatalf("valid env: %v", err)
	}
	// FromEnv must hash with the value exactly as given (same vector as New).
	if got := h.Sum("hello"); got != "db68b47b63c2397eac785025b1c9c2103ae06c28998234a783b3eb6453d1ad70" {
		t.Fatalf("FromEnv Sum(hello) = %s", got)
	}
}

// A stray "\r" (CRLF .env file) or "\n" would silently change every hash
// and lock out every key, so whitespace around the pepper is an error.
func TestFromEnvRejectsWhitespace(t *testing.T) {
	for _, v := range []string{string(pepper) + "\n", string(pepper) + "\r", " " + string(pepper)} {
		t.Setenv("IV_KEY_PEPPER", v)
		_, err := FromEnv()
		if err == nil || !strings.Contains(err.Error(), "IV_KEY_PEPPER") || strings.Contains(err.Error(), string(pepper)) {
			t.Errorf("pepper %q: err = %v, want whitespace error naming the variable without its value", v, err)
		}
	}
}

func TestWarnDevPepper(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	WarnDevPepper(log, "a-real-pepper-0123456789abcdef0123456789")
	if buf.Len() != 0 {
		t.Fatalf("warned for a real pepper: %q", buf.String())
	}
	WarnDevPepper(log, DevPepper)
	if !strings.Contains(buf.String(), `"level":"WARN"`) || strings.Contains(buf.String(), DevPepper) {
		t.Fatalf("log = %q, want a WARN that does not print the pepper", buf.String())
	}
}
