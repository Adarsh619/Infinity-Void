//go:build e2e

package e2e

import (
	"crypto/rand"
	"fmt"
	"testing"
)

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
