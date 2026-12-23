//go:build kind

// Package kind tests the Helm chart on a real cluster. The tests run in order on one installation:
//
//	bash test/kind/setup.sh && go test -count=1 -tags=kind -timeout 15m ./test/kind/ -v
package kind

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	name    = "infinity-void"
	gateway = "http://" + name + "-gateway.iv.svc"

	// Added to the example documents of the guide, which the tests upload too.
	routes = `
  - {path_prefix: /open, upstream: "http://echo:5678", key: ip, policy: {name: open, rate: 10000, period: 1s, burst: 10000}}
  - {path_prefix: /limited, upstream: "http://echo:5678", key: ip, policy: {name: limited, rate: 5, period: 1h, burst: 5}}
  - {path_prefix: /key, upstream: "http://echo:5678", key: api_key, policy: {name: key, rate: 1000, period: 1s, burst: 1000}}
  - {path_prefix: /private, upstream: "https://private.edge.svc:8443", key: ip, policy: {name: private, rate: 100, period: 1s, burst: 100}}
  - {path_prefix: /public, upstream: "https://example.com", key: ip, policy: {name: public, rate: 100, period: 1s, burst: 100}}
`
	descriptors = `
      - {key: id, rate_limit: {unit: hour, requests_per_unit: 2}}
`
)

func example(t *testing.T, file, more string) string {
	t.Helper()
	b, err := os.ReadFile("../../deploy/helm/examples/" + file)
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.ReplaceAll(strings.TrimSpace(string(b))+more, "http://echo:5678", "http://echo.edge.svc:5678")
	return doc + "store_timeout: 1s\n" // a slow machine must not turn a denial into a fail-open
}

func command(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "KUBECONFIG=.work/kubeconfig")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s: %w: %s", strings.Join(args[:min(5, len(args))], " "), err, errOut.String())
	}
	return out.String(), nil
}

func run(t *testing.T, args ...string) string {
	t.Helper()
	out, err := command(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func kubectl(t *testing.T, args ...string) string {
	t.Helper()
	return run(t, append([]string{"kubectl", "--namespace", "iv"}, args...)...)
}

// probe runs the client in the pod of a namespace and returns its lines.
func probe(t *testing.T, namespace string, args ...string) []string {
	t.Helper()
	out := run(t, append([]string{"kubectl", "--namespace", namespace, "exec", "client", "--", "/tmp/probe"}, args...)...)
	return strings.Split(out, "\n")
}

func eventually(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	start := time.Now()
	for !ok() {
		if time.Since(start) > limit {
			t.Fatalf("not within %s: %s", limit, what)
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Logf("%s after %s", what, time.Since(start).Round(100*time.Millisecond))
}

type pod struct {
	Metadata struct {
		Name              string
		DeletionTimestamp string
	}
	Spec   struct{ NodeName string }
	Status struct {
		Phase, PodIP      string
		ContainerStatuses []struct {
			Ready        bool
			RestartCount int
			ContainerID  string
		}
	}
}

func (p pod) ready() bool {
	return len(p.Status.ContainerStatuses) == 1 && p.Status.ContainerStatuses[0].Ready
}

// pods returns a component's pods that aren't being deleted.
func pods(t *testing.T, component string) []pod {
	t.Helper()
	var list struct{ Items []pod }
	out := kubectl(t, "get", "pods", "--output=json", "--selector=app.kubernetes.io/component="+component)
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(list.Items, func(p pod) bool { return p.Metadata.DeletionTimestamp != "" })
}

func allReady(t *testing.T, component string, n int) bool {
	t.Helper()
	l := pods(t, component)
	return len(l) == n && !slices.ContainsFunc(l, func(p pod) bool { return !p.ready() })
}

// control calls the admin API over TLS, through a port-forward of its own.
func control(t *testing.T, method, path, body string, want int) map[string]any {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	forward := exec.CommandContext(ctx, "kubectl", "--namespace", "iv", "port-forward", "service/"+name+"-ivcontrol", ":8090")
	forward.Env = append(os.Environ(), "KUBECONFIG=.work/kubeconfig")
	var errOut bytes.Buffer
	forward.Stderr = &errOut
	stdout, err := forward.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := forward.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = forward.Wait() }() // a second Wait only returns an error
	buf := make([]byte, 200)
	n, _ := stdout.Read(buf) // "Forwarding from 127.0.0.1:12345 -> 8090"
	addr := regexp.MustCompile(`127\.0\.0\.1:\d+`).FindString(string(buf[:n]))
	if addr == "" {
		cancel()
		_ = forward.Wait() // errOut is complete now
		t.Fatalf("port-forward printed %q, %s", buf[:n], errOut.String())
	}

	ca, err := os.ReadFile(".work/ca.crt")
	if err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(".work/admin.key")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", addr)
		},
	}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequest(method, "https://"+name+"-ivcontrol.iv.svc:8090"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+string(key))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != want {
		t.Fatalf("%s %s = %d, want %d: %s %v", method, path, resp.StatusCode, want, raw, err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// underLoad sends 50 requests per second while f runs and until the old pods are gone; none may fail.
func underLoad(t *testing.T, f func()) {
	t.Helper()
	run(t, "kubectl", "--namespace", "edge", "exec", "client", "--", "rm", "-f", "/tmp/stop")
	done := make(chan string, 1)
	go func() {
		out, err := command(t, "kubectl", "--namespace", "edge", "exec", "client", "--", "/tmp/probe", "load", "50", gateway+"/open")
		done <- fmt.Sprint(strings.TrimSpace(out), " ", err)
	}()
	defer func() {
		run(t, "kubectl", "--namespace", "edge", "exec", "client", "--", "touch", "/tmp/stop")
		out := <-done
		t.Log(out)
		if !strings.Contains(out, " 0 failed") {
			t.Errorf("requests failed under load: %s", out)
		}
	}()
	time.Sleep(2 * time.Second)
	f()
	eventually(t, time.Minute, "no gateway pod is shutting down", func() bool {
		all := strings.Fields(kubectl(t, "get", "pods", "--output=name", "--selector=app.kubernetes.io/component=gateway"))
		return len(all) == len(pods(t, "gateway"))
	})
}

func statusOnEveryPod(t *testing.T, key, path string) []string {
	t.Helper()
	args := []string{"status", key}
	for _, p := range pods(t, "gateway") {
		args = append(args, "http://"+p.Status.PodIP+":8080"+path)
	}
	return probe(t, "edge", args...)
}

func only(l []string, want string) bool {
	return len(l) > 0 && !slices.ContainsFunc(l, func(s string) bool { return s != want })
}

func TestChart(t *testing.T) {
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, args := range [][]string{
			{"get", "pods,hpa", "--output=wide"},
			{"get", "events", "--sort-by=.lastTimestamp"},
			{"logs", "--selector=app.kubernetes.io/name=infinity-void", "--prefix", "--tail=30", "--max-log-requests=20"},
		} {
			cmd := exec.Command("kubectl", append([]string{"--kubeconfig=.work/kubeconfig", "--namespace=iv"}, args...)...)
			out, _ := cmd.CombinedOutput() // t.Context() has ended
			t.Logf("%v\n%s", args, out)
		}
	})
	step := func(name string, f func(t *testing.T)) {
		if !t.Run(name, f) {
			t.FailNow() // later steps build on it
		}
	}
	step("first config", firstConfig)
	step("traffic", traffic)
	step("certificate authorities", authorities)
	step("ratelimitd", ratelimitd)
	step("network policies", networkPolicies)
	step("rolling update", rollingUpdate)
	step("outage", outage)
	step("upgrade", upgrade)
	step("uninstall", uninstall)
}

func firstConfig(t *testing.T) {
	eventually(t, 3*time.Minute, "ivcontrol is ready", func() bool { return allReady(t, "ivcontrol", 2) })
	eventually(t, time.Minute, "the nodes run", func() bool {
		l := append(pods(t, "gateway"), pods(t, "ratelimitd")...)
		return len(l) == 4 && !slices.ContainsFunc(l, func(p pod) bool { return p.Status.Phase != "Running" })
	})
	time.Sleep(45 * time.Second) // longer than the liveness probe tolerates failures (30s), plus the 5s shutdown pause
	for _, c := range []string{"gateway", "ratelimitd"} {
		for _, p := range pods(t, c) {
			if p.ready() || p.Status.ContainerStatuses[0].RestartCount != 0 {
				t.Errorf("%s waits for its first config: %+v, want it running, not ready and not restarted", p.Metadata.Name, p.Status)
			}
		}
	}
	for kind, doc := range map[string]string{"gateway": example(t, "gateway.yaml", routes), "ratelimitd": example(t, "ratelimitd.yaml", descriptors)} {
		v := control(t, "POST", "/v1/configs/"+kind+"/versions", doc, 201)["version"]
		control(t, "POST", "/v1/configs/"+kind+"/activate", fmt.Sprintf(`{"version":%v}`, v), 200)
	}
	eventually(t, 30*time.Second, "the nodes are ready", func() bool { return allReady(t, "gateway", 2) && allReady(t, "ratelimitd", 2) })
	// A pod is ready a moment before every machine routes its Service to it.
	eventually(t, 15*time.Second, "both Services answer", func() bool {
		return only(probe(t, "edge", "status", "", gateway+"/open"), "200") &&
			only(probe(t, "edge", "tcp", name+"-ratelimitd.iv.svc:8081"), "open")
	})
	if l := pods(t, "gateway"); l[0].Spec.NodeName == l[1].Spec.NodeName {
		t.Errorf("both gateway pods run on %s", l[0].Spec.NodeName)
	}
}

func traffic(t *testing.T) {
	var codes []string
	for range 6 {
		codes = append(codes, probe(t, "edge", "status", "", gateway+"/limited")...)
	}
	if want := []string{"200", "200", "200", "200", "200", "429"}; !slices.Equal(codes, want) {
		t.Errorf("codes %v, want %v: the pods share one limit", codes, want)
	}

	if got := probe(t, "edge", "status", "", gateway+"/echo", gateway+"/partner"); !slices.Equal(got, []string{"200", "401"}) {
		t.Errorf("the example's routes: %v", got)
	}

	key, _ := control(t, "POST", "/v1/keys", `{"id":"kind","tenant":"kind"}`, 201)["key"].(string)
	eventually(t, 5*time.Second, "a new key works on every pod", func() bool { return only(statusOnEveryPod(t, key, "/key"), "200") })
	control(t, "POST", "/v1/keys/kind/revoke", "", 200)
	eventually(t, 5*time.Second, "a revoked key is refused on every pod", func() bool { return only(statusOnEveryPod(t, key, "/key"), "401") })
}

// That the nodes got a config proves that they trust ivcontrol's authority. Neither it nor the extra one may replace the public ones.
func authorities(t *testing.T) {
	if got := probe(t, "edge", "status", "", gateway+"/private"); got[0] != "200" {
		t.Errorf("an upstream signed by the extra authority: %v", got)
	}
	eventually(t, 30*time.Second, "an upstream with a public certificate answers", func() bool {
		got := probe(t, "edge", "status", "", gateway+"/public")[0]
		return len(got) == 3 && got[0] != '5' // example.com itself answers 404
	})
}

func ratelimitd(t *testing.T) {
	addr := name + "-ratelimitd.iv.svc:8081"
	var codes []string
	for range 3 {
		codes = append(codes, probe(t, "edge", "rls", addr, "edge", "id", "a")...)
	}
	if want := []string{"OK", "OK", "OVER_LIMIT"}; !slices.Equal(codes, want) {
		t.Errorf("codes %v, want %v", codes, want)
	}
	if got := probe(t, "foreign", "rls", addr, "edge", "id", "b"); got[0] == "OK" {
		t.Errorf("a pod that isn't allowed got %v", got)
	}
}

func networkPolicies(t *testing.T) {
	svc := func(component, port string) string { return name + "-" + component + ".iv.svc:" + port }
	addrs := []string{svc("gateway", "80"), svc("ratelimitd", "8081"), svc("ivcontrol", "8090"), svc("valkey", "6379"), svc("postgres", "5432")}
	for component, port := range map[string]string{"gateway": "9090", "ratelimitd": "9091", "ivcontrol": "9090"} {
		addrs = append(addrs, pods(t, component)[0].Status.PodIP+":"+port)
	}
	for ns, want := range map[string][]string{
		"foreign": {"open", "closed", "closed", "closed", "closed", "closed", "closed", "closed"},
		"edge":    {"open", "open", "closed", "closed", "closed", "open", "open", "open"},
	} {
		if got := probe(t, ns, append([]string{"tcp"}, addrs...)...); !slices.Equal(got, want) {
			t.Errorf("from %s: %v, want %v for %v", ns, got, want, addrs)
		}
	}
}

func rollingUpdate(t *testing.T) {
	underLoad(t, func() {
		kubectl(t, "rollout", "restart", "deployment/"+name+"-gateway")
		kubectl(t, "rollout", "status", "deployment/"+name+"-gateway", "--timeout=2m")
	})
}

// lastSeen returns when each node polled last, by name.
func lastSeen(t *testing.T) map[string]any {
	t.Helper()
	m := map[string]any{}
	for _, n := range control(t, "GET", "/v1/nodes", "", 200)["nodes"].([]any) {
		n := n.(map[string]any)
		m[n["name"].(string)] = n["last_seen"]
	}
	return m
}

func outage(t *testing.T) {
	before := lastSeen(t)
	kubectl(t, "scale", "deployment/"+name+"-ivcontrol", "--replicas=0")
	eventually(t, time.Minute, "ivcontrol is gone", func() bool {
		return kubectl(t, "get", "pods", "--output=name", "--selector=app.kubernetes.io/component=ivcontrol") == ""
	})
	underLoad(t, func() { time.Sleep(3 * time.Second) })

	victim := pods(t, "gateway")[0]
	id := strings.TrimPrefix(victim.Status.ContainerStatuses[0].ContainerID, "containerd://")
	run(t, "docker", "exec", victim.Spec.NodeName, "crictl", "stop", "--timeout", "0", id)
	eventually(t, 30*time.Second, "the killed gateway is back from its cache", func() bool {
		i := slices.IndexFunc(pods(t, "gateway"), func(p pod) bool { return p.Metadata.Name == victim.Metadata.Name })
		return i >= 0 && pods(t, "gateway")[i].Status.ContainerStatuses[0].RestartCount == 1 && allReady(t, "gateway", 2)
	})
	if got := statusOnEveryPod(t, "", "/open"); !only(got, "200") {
		t.Errorf("without ivcontrol: %v", got)
	}

	kubectl(t, "scale", "deployment/"+name+"-ivcontrol", "--replicas=2")
	eventually(t, time.Minute, "ivcontrol is back", func() bool { return allReady(t, "ivcontrol", 2) })
	eventually(t, 45*time.Second, "every node polls again", func() bool {
		now := lastSeen(t)
		return !slices.ContainsFunc(append(pods(t, "gateway"), pods(t, "ratelimitd")...), func(p pod) bool {
			seen, ok := now[p.Metadata.Name]
			return !ok || seen == before[p.Metadata.Name]
		})
	})
}

// Also switches autoscaling on and off again: for a moment, that leaves one pod.
func upgrade(t *testing.T) {
	upgradeTo := func(ready int, args ...string) {
		t.Helper()
		run(t, append([]string{"helm", "upgrade", name, "../../deploy/helm/infinity-void", "--namespace=iv", "--values=values.yaml"}, args...)...)
		kubectl(t, "rollout", "status", "deployment/"+name+"-gateway", "--timeout=2m")
		eventually(t, time.Minute, fmt.Sprintf("%d gateway pods after %v", ready, args), func() bool { return allReady(t, "gateway", ready) })
	}
	underLoad(t, func() {
		upgradeTo(2, "--set=gateway.resources.requests.memory=80Mi")
		upgradeTo(3, "--set=gateway.autoscaling.enabled=true,gateway.autoscaling.minReplicas=3")
		upgradeTo(2, "--set=gateway.replicas=2")

		// Another port, as the guide says: first the config, then the chart. A pod uses the port only after a restart.
		doc := strings.Replace(example(t, "gateway.yaml", routes), `listen: ":8080"`, `listen: ":8000"`, 1)
		v := control(t, "POST", "/v1/configs/gateway/versions", doc, 201)["version"]
		control(t, "POST", "/v1/configs/gateway/activate", fmt.Sprintf(`{"version":%v,"expected":1}`, v), 200)
		upgradeTo(2, "--set=gateway.port=8000")
	})
}

func uninstall(t *testing.T) {
	run(t, "helm", "uninstall", name, "--namespace=iv", "--wait")
	want := "configmap/iv-extra-ca secret/iv-admin-keys secret/iv-control-tls secret/iv-database secret/iv-node-key secret/iv-pepper"
	eventually(t, time.Minute, "only the owner's ConfigMap and Secrets are left", func() bool {
		out := kubectl(t, "get", "all,secrets,networkpolicies,poddisruptionbudgets,horizontalpodautoscalers,configmaps,persistentvolumeclaims", "--output=name")
		l := slices.DeleteFunc(strings.Fields(out), func(s string) bool { return s == "configmap/kube-root-ca.crt" })
		slices.Sort(l)
		return strings.Join(l, " ") == want
	})
}
