//go:build e2e

package e2e

import (
	"crypto/rand"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
)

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

// Both routes allow 5 per minute and id (deploy/compose/ratelimitd.yaml), so
// one token comes back every 12s: far slower than these loops.
func TestEnvoyRateLimited(t *testing.T) {
	id := rand.Text()
	for i := range 5 {
		if resp := viaEnvoy(t, "/rl", id); resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i+1, resp.StatusCode)
		}
	}
	resp := viaEnvoy(t, "/rl", id)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("X-Envoy-Ratelimited") != "true" {
		t.Fatalf("request 6: status %d, headers %v, want 429 from Envoy", resp.StatusCode, resp.Header)
	}
	if resp := viaEnvoy(t, "/rl", rand.Text()); resp.StatusCode != http.StatusOK {
		t.Fatalf("another id: status %d, want 200 from its own bucket", resp.StatusCode)
	}
}

func TestEnvoyShadowNeverLimits(t *testing.T) {
	id, before := rand.Text(), shadowDenials(t)
	for i := range 8 {
		if resp := viaEnvoy(t, "/shadow", id); resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200 in shadow mode", i+1, resp.StatusCode)
		}
	}
	// Envoy also returns 200 when it can't reach ratelimitd, so check that
	// ratelimitd saw the requests and would have denied the last three.
	if got := shadowDenials(t) - before; got != 3 {
		t.Fatalf("%v shadow denials counted, want 3", got)
	}
}

// shadowDenials reads the counter for the shadow_id limit.
func shadowDenials(t *testing.T) float64 {
	t.Helper()
	resp, err := http.Get(ratelimitdURL() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "iv_rls_descriptors_total{") &&
			strings.Contains(line, `outcome="shadow_over_limit"`) && strings.Contains(line, `policy="rls.edge.shadow_id"`) {
			n, err := strconv.ParseFloat(line[strings.LastIndex(line, " ")+1:], 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	return 0
}

// Values that once made ratelimitd return an error, which Envoy lets through.
func TestEnvoyHostileValuesLimited(t *testing.T) {
	for name, prefix := range map[string]string{"long": strings.Repeat("a", 50_000), "invalid UTF-8": "\xff\xfe"} {
		id := prefix + rand.Text()
		for range 5 {
			viaEnvoy(t, "/rl", id)
		}
		if resp := viaEnvoy(t, "/rl", id); resp.StatusCode != http.StatusTooManyRequests {
			t.Errorf("%s: request 6 got %d, want 429", name, resp.StatusCode)
		}
	}
}

func ratelimitdURL() string {
	if u := os.Getenv("RATELIMITD_METRICS_URL"); u != "" {
		return u
	}
	return "http://localhost:19091"
}

func TestRatelimitdHealthz(t *testing.T) {
	resp, err := http.Get(ratelimitdURL() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status %d", resp.StatusCode)
	}
}
