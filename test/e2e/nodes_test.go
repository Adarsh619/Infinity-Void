//go:build e2econtrol

// These tests need the stack in which the nodes follow the control plane, with
// an active config of each kind (see "Run nodes from the control plane" in the README):
//
//	docker compose -f deploy/compose/docker-compose.yml -f deploy/compose/docker-compose.control.yml up -d --build
//	go test -tags=e2econtrol ./test/e2e/ -v
package e2e

import (
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Names from docker-compose.control.yml.
var nodeNames = map[string]string{"gateway": "compose-gateway", "ratelimitd": "compose-ratelimitd"}

// eventually waits up to 5s: the promise is about 2.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within 5s: %s", what)
		}
	}
}

func fleetRow(t *testing.T, kind string) map[string]any {
	t.Helper()
	for _, n := range control(t, "GET", "/v1/nodes", "", 200)["nodes"].([]any) {
		if n := n.(map[string]any); n["kind"] == kind && n["name"] == nodeNames[kind] {
			return n
		}
	}
	t.Fatalf("%s isn't in the fleet view (is the control override in use?)", nodeNames[kind])
	return nil
}

func activate(t *testing.T, kind string, version, expected any) {
	t.Helper()
	control(t, "POST", "/v1/configs/"+kind+"/activate", fmt.Sprintf(`{"version":%v,"expected":%v}`, version, expected), 200)
	eventually(t, fmt.Sprintf("%s runs version %v", kind, version), func() bool {
		n := fleetRow(t, kind)
		return n["version"] == version && n["error"] == ""
	})
}

// useConfig activates doc for this test, then the version from before.
func useConfig(t *testing.T, kind, doc string) {
	t.Helper()
	before := fleetRow(t, kind)["active_version"]
	version := control(t, "POST", "/v1/configs/"+kind+"/versions?comment=e2e", doc, 201)["version"]
	t.Cleanup(func() { activate(t, kind, before, version) })
	activate(t, kind, version, before)
}

func composeFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../deploy/compose/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func gatewayStatus(t *testing.T, path, key string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestGatewayFollowsControlPlane(t *testing.T) {
	id := rand.Text()
	path := "/e2e-" + id
	if c := gatewayStatus(t, path, ""); c != 404 {
		t.Fatalf("%s before the change: %d, want 404", path, c)
	}
	useConfig(t, "gateway", composeFile(t, "gateway.yaml")+fmt.Sprintf(
		"  - {path_prefix: %s, upstream: 'http://echo:5678', key: api_key, policy: {name: e2e-%s, rate: 100, period: 1s, burst: 100}}\n", path, id))

	key, _ := control(t, "POST", "/v1/keys", fmt.Sprintf(`{"id":"e2e-%s","tenant":"e2e"}`, id), 201)["key"].(string)
	t.Cleanup(func() { control(t, "POST", "/v1/keys/e2e-"+id+"/revoke", "", 200) }) // also after a failure
	eventually(t, "the new key works", func() bool { return gatewayStatus(t, path, key) == 200 })
	if c := gatewayStatus(t, path, "wrong"); c != 401 {
		t.Errorf("a wrong key: %d, want 401", c)
	}
	control(t, "POST", "/v1/keys/e2e-"+id+"/revoke", "", 200)
	eventually(t, "the revoked key is refused", func() bool { return gatewayStatus(t, path, key) == 401 })
}

func TestEnvoyFollowsControlPlane(t *testing.T) {
	id := rand.Text()
	doc := strings.Replace(composeFile(t, "ratelimitd.yaml"), "    descriptors:\n",
		"    descriptors:\n      - {key: test_id, value: "+id+", rate_limit: {unit: minute, requests_per_unit: 2}}\n", 1)
	useConfig(t, "ratelimitd", doc)
	var codes []int
	for range 3 {
		codes = append(codes, viaEnvoy(t, "/rl", id).StatusCode)
	}
	if !slices.Equal(codes, []int{200, 200, 429}) {
		t.Errorf("codes = %v, want the new limit of 2", codes)
	}
}

func TestFleetView(t *testing.T) {
	for kind := range nodeNames {
		n := fleetRow(t, kind)
		seen, err := time.Parse(time.RFC3339, n["last_seen"].(string))
		if err != nil || time.Since(seen) > time.Minute {
			t.Errorf("%s was last seen %v, %v", kind, n["last_seen"], err)
		}
		if n["version"] != n["active_version"] || n["version"] == 0.0 || n["error"] != "" || n["key_id"] != "dev-node" {
			t.Errorf("%s = %v", kind, n)
		}
	}
}
