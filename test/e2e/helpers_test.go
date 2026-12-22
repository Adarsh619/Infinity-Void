//go:build e2e || e2econtrol

package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

func baseURL() string {
	if u := os.Getenv("GATEWAY_URL"); u != "" {
		return u
	}
	return "http://localhost:8080"
}

func envoyURL() string {
	if u := os.Getenv("ENVOY_URL"); u != "" {
		return u
	}
	return "http://localhost:10000"
}

// viaEnvoy sends one GET through Envoy, which asks ratelimitd about id.
func viaEnvoy(t *testing.T, path, id string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, envoyURL()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-Id", id)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v (is the compose stack up?)", path, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

// devAdminKey is the DEV-ONLY key in deploy/compose/admin-keys.dev.yaml. It
// works only with the compose default pepper.
const devAdminKey = "X3QJJLOTJTBVRR4TOSF2LTJPXA"

func control(t *testing.T, method, path, body string, want int) map[string]any {
	t.Helper()
	base := os.Getenv("CONTROL_URL")
	if base == "" {
		base = "http://localhost:8090"
	}
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+devAdminKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%v (is the compose stack up?)", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, resp.StatusCode, want, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
