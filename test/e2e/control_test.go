//go:build e2e

package e2e

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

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

// Random names, so it can run again on the same database. It activates nothing.
func TestControlPlane(t *testing.T) {
	id := "e2e-" + rand.Text()
	doc := "# " + id + "\nvalkey_addr: valkey:6379\nroutes:\n" +
		"  - {path_prefix: /e2e, upstream: 'http://echo:5678', key: ip, policy: {name: e2e, rate: 1, period: 1s, burst: 1}}\n"
	version := control(t, "POST", "/v1/configs/gateway/versions?comment=e2e", doc, 201)["version"]
	list := control(t, "GET", "/v1/configs/gateway/versions?limit=1", "", 200)["versions"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["version"] != version {
		t.Errorf("the newest version is %v, want %v", list, version)
	}

	if key, _ := control(t, "POST", "/v1/keys", fmt.Sprintf(`{"id":%q,"tenant":"e2e"}`, id), 201)["key"].(string); key == "" {
		t.Error("no key in the answer")
	}
	control(t, "POST", "/v1/keys/"+id+"/revoke", "", 200)

	want := map[string]bool{"key.create " + id: true, "key.revoke " + id: true, fmt.Sprintf("config.create gateway/%v", version): true}
	for _, e := range control(t, "GET", "/v1/audit", "", 200)["entries"].([]any) {
		e := e.(map[string]any)
		if e["actor"] == "dev-admin" {
			delete(want, fmt.Sprint(e["action"], " ", e["target"]))
		}
	}
	if len(want) > 0 {
		t.Errorf("missing from the audit log: %v", want)
	}
}
