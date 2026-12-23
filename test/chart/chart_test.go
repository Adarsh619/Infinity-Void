//go:build chart

// Package chart renders the Helm chart and checks the objects. It needs helm
// in PATH, and Docker for kubeconform: go test -tags=chart ./test/chart/
package chart

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.yaml.in/yaml/v3"
)

const (
	chartDir    = "../../deploy/helm/infinity-void"
	kubeconform = "ghcr.io/yannh/kubeconform:v0.8.0@sha256:faffaf43f95aa6425306e1ab8d6fcad72acb9049158f38e574c085ea1ec0f64e"

	component = "app.kubernetes.io/component"
)

type labels = map[string]string

type secretRef struct {
	Name     string `yaml:"name"`
	Key      string `yaml:"key"`
	Optional bool   `yaml:"optional"`
}

type envVar struct {
	Name      string `yaml:"name"`
	Value     string `yaml:"value"`
	ValueFrom struct {
		SecretKeyRef secretRef `yaml:"secretKeyRef"`
	} `yaml:"valueFrom"`
}

type probe struct {
	HTTPGet struct {
		Path, Port, Scheme string
	} `yaml:"httpGet"`
	PeriodSeconds    int `yaml:"periodSeconds"`
	FailureThreshold int `yaml:"failureThreshold"`
}

type container struct {
	Name    string   `yaml:"name"`
	Image   string   `yaml:"image"`
	Command []string `yaml:"command"`
	Args    []string `yaml:"args"`
	Env     []envVar `yaml:"env"`
	EnvFrom []any    `yaml:"envFrom"`
	Ports   []struct {
		Name          string `yaml:"name"`
		ContainerPort int    `yaml:"containerPort"`
	} `yaml:"ports"`
	SecurityContext struct {
		AllowPrivilegeEscalation *bool `yaml:"allowPrivilegeEscalation"`
		ReadOnlyRootFilesystem   bool  `yaml:"readOnlyRootFilesystem"`
		Privileged               bool  `yaml:"privileged"`
		Capabilities             struct{ Add, Drop []string }
	} `yaml:"securityContext"`
	StartupProbe   *probe `yaml:"startupProbe"`
	LivenessProbe  *probe `yaml:"livenessProbe"`
	ReadinessProbe *probe `yaml:"readinessProbe"`
	Lifecycle      struct {
		PreStop struct{ Sleep struct{ Seconds int } } `yaml:"preStop"`
	} `yaml:"lifecycle"`
	Resources    map[string]map[string]string `yaml:"resources"`
	VolumeMounts []struct {
		Name      string `yaml:"name"`
		MountPath string `yaml:"mountPath"`
	} `yaml:"volumeMounts"`
}

type podSpec struct {
	AutomountServiceAccountToken *bool `yaml:"automountServiceAccountToken"`
	EnableServiceLinks           *bool `yaml:"enableServiceLinks"`
	SecurityContext              struct {
		RunAsNonRoot   bool                  `yaml:"runAsNonRoot"`
		RunAsUser      int                   `yaml:"runAsUser"`
		SeccompProfile struct{ Type string } `yaml:"seccompProfile"`
	} `yaml:"securityContext"`
	TerminationGracePeriodSeconds int         `yaml:"terminationGracePeriodSeconds"`
	InitContainers                []container `yaml:"initContainers"`
	Containers                    []container `yaml:"containers"`
	TopologySpreadConstraints     []struct {
		TopologyKey       string `yaml:"topologyKey"`
		WhenUnsatisfiable string `yaml:"whenUnsatisfiable"`
		LabelSelector     struct {
			MatchLabels labels `yaml:"matchLabels"`
		} `yaml:"labelSelector"`
	} `yaml:"topologySpreadConstraints"`
	Volumes []struct {
		Name     string         `yaml:"name"`
		EmptyDir map[string]any `yaml:"emptyDir"`
		Secret   *struct {
			SecretName string `yaml:"secretName"`
			Items      []struct{ Key, Path string }
		} `yaml:"secret"`
		ConfigMap *struct {
			Name  string `yaml:"name"`
			Items []struct{ Key, Path string }
		} `yaml:"configMap"`
	} `yaml:"volumes"`
}

type rule struct {
	From  []any `yaml:"from"`
	Ports []struct {
		Port string `yaml:"port"`
	} `yaml:"ports"`
}

type object struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name   string `yaml:"name"`
		Labels labels `yaml:"labels"`
	} `yaml:"metadata"`
	Spec struct {
		Replicas *int      `yaml:"replicas"`
		Selector yaml.Node `yaml:"selector"`
		Strategy struct {
			RollingUpdate struct {
				MaxUnavailable *int `yaml:"maxUnavailable"`
			} `yaml:"rollingUpdate"`
		} `yaml:"strategy"`
		Template struct {
			Metadata struct {
				Labels labels `yaml:"labels"`
			} `yaml:"metadata"`
			Spec podSpec `yaml:"spec"`
		} `yaml:"template"`
		Type                  string `yaml:"type"`
		ExternalTrafficPolicy string `yaml:"externalTrafficPolicy"`
		Ports                 []struct {
			Port       int    `yaml:"port"`
			TargetPort string `yaml:"targetPort"`
		} `yaml:"ports"`
		PodSelector struct {
			MatchLabels labels `yaml:"matchLabels"`
		} `yaml:"podSelector"`
		PolicyTypes    []string                    `yaml:"policyTypes"`
		Ingress        []rule                      `yaml:"ingress"`
		MaxUnavailable int                         `yaml:"maxUnavailable"`
		MinReplicas    int                         `yaml:"minReplicas"`
		MaxReplicas    int                         `yaml:"maxReplicas"`
		ScaleTargetRef struct{ Kind, Name string } `yaml:"scaleTargetRef"`
		Metrics        []struct {
			Resource struct {
				Target struct {
					AverageUtilization int `yaml:"averageUtilization"`
				} `yaml:"target"`
			} `yaml:"resource"`
		} `yaml:"metrics"`
	} `yaml:"spec"`
}

// selector returns the pod labels that a Service, Deployment, budget or policy selects.
func (o object) selector(t *testing.T) labels {
	t.Helper()
	if o.Kind == "NetworkPolicy" {
		return o.Spec.PodSelector.MatchLabels
	}
	if o.Kind == "Service" {
		var l labels
		if err := o.Spec.Selector.Decode(&l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	var s struct {
		MatchLabels labels `yaml:"matchLabels"`
	}
	if err := o.Spec.Selector.Decode(&s); err != nil {
		t.Fatal(err)
	}
	return s.MatchLabels
}

func helm(args ...string) (string, error) {
	var out, errOut bytes.Buffer
	cmd := exec.Command("helm", args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", errors.Join(err, errors.New(errOut.String()))
	}
	return out.String(), nil
}

func template(values string, args ...string) (string, error) {
	return helm(append([]string{"template", "rel", chartDir, "--namespace", "apps", "--values", "values/" + values + ".yaml"}, args...)...)
}

// rendered holds one render per variant: the tests share them, because starting helm is slow on Windows.
var rendered sync.Map

func renderOnce(values string) (string, error) {
	f, _ := rendered.LoadOrStore(values, sync.OnceValues(func() (string, error) { return template(values) }))
	return f.(func() (string, error))()
}

func render(t *testing.T, values string, args ...string) []object {
	t.Helper()
	out, err := renderOnce(values)
	if len(args) > 0 {
		out, err = template(values, args...)
	}
	if err != nil {
		t.Fatal(err)
	}
	var objs []object
	for dec := yaml.NewDecoder(strings.NewReader(out)); ; {
		var o object
		if err := dec.Decode(&o); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if o.Kind != "" {
			objs = append(objs, o)
		}
	}
	if len(objs) == 0 {
		t.Fatal("nothing rendered")
	}
	return objs
}

// all returns the objects of a kind by component.
func all(t *testing.T, objs []object, kind string) map[string]object {
	t.Helper()
	m := map[string]object{}
	for _, o := range objs {
		if o.Kind != kind {
			continue
		}
		c := o.Metadata.Labels[component]
		if _, dup := m[c]; dup || c == "" {
			t.Fatalf("%s %s: component %q is empty or used twice", kind, o.Metadata.Name, c)
		}
		m[c] = o
	}
	return m
}

func names[V any](m map[string]V) string {
	return strings.Join(slices.Sorted(maps.Keys(m)), " ")
}

func variants(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("values/*.yaml")
	if err != nil || len(files) < 4 {
		t.Fatalf("values/*.yaml: %v, %v", files, err)
	}
	for i, f := range files {
		files[i] = strings.TrimSuffix(filepath.Base(f), ".yaml")
	}
	return files
}

func env(c container, name string) (envVar, bool) {
	i := slices.IndexFunc(c.Env, func(e envVar) bool { return e.Name == name })
	if i < 0 {
		return envVar{}, false
	}
	return c.Env[i], true
}

func TestChartRefuses(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		values, set, want string
	}{
		"no pepper":                {"minimal", "secrets.pepper=", "secrets.pepper"},
		"no node key":              {"minimal", "secrets.nodeKey=", "secrets.nodeKey"},
		"no database":              {"minimal", "secrets.database=", "secrets.database"},
		"no admin keys":            {"minimal", "secrets.adminKeys=", "secrets.adminKeys"},
		"neither TLS nor plain":    {"minimal", "ivcontrol.tls.secretName=", "ivcontrol.allowPlaintext"},
		"TLS and plain":            {"minimal", "ivcontrol.allowPlaintext=true", "ivcontrol.allowPlaintext"},
		"CA without TLS":           {"plaintext", "ivcontrol.tls.ca=true", "ivcontrol.tls.ca"},
		"unknown setting":          {"minimal", "gatewy.replicas=3", "gatewy"},
		"typo":                     {"minimal", "gateway.replica=3", "replica"},
		"typo further down":        {"minimal", "ivcontrol.tls.secretname=x", "secretname"},
		"secret value, not a name": {"minimal", "secrets.pepper=0123456789 0123456789", "pepper"},
		"port out of range":        {"minimal", "gateway.port=70000", "port"},
		"replicas as text":         {"minimal", "gateway.replicas=two", "replicas"},
		"tag and digest":           {"full", "image.tag=1.2.3", "image.tag"},
		"trial and Valkey login":   {"trial", "secrets.valkey=x", "secrets.valkey"},
		"trial and Valkey TLS":     {"trial", "valkey.tls=true", "valkey.tls"},
		"peer that allows nothing": {"trial", "ratelimitd.allowedFrom[0].podselector=x", "allowedFrom"},
		"port used twice":          {"minimal", "gateway.metricsPort=8080", "gateway.metricsPort"},
		"health port":              {"minimal", "gateway.port=8070", "8070"},
		"TLS secret, not a name":   {"minimal", "ivcontrol.tls.secretName=0123456789 0123456789", "ivcontrol.tls.secretName"},
		"extra CA, not a name":     {"minimal", "extraCA.configMap=-----BEGIN CERTIFICATE-----", "extraCA.configMap"},
		"policies set to null":     {"minimal", "networkPolicies.enabled=null", "networkPolicies"},
		"replicas set to null":     {"minimal", "gateway.replicas=null", "replicas"},
		"TLS set to null":          {"minimal", "ivcontrol.tls=null", "tls"},
		"more min than max":        {"full", "gateway.autoscaling.minReplicas=21", "gateway.autoscaling.minReplicas"},
		"address block without IP": {"trial", "ivcontrol.allowedFrom[0].ipBlock.except=x", "ipBlock"},
		"the chart's own variable": {"minimal", "gateway.extraEnv[0].name=IV_KEY_PEPPER", "extraEnv"},
		"another list of roots":    {"minimal", "ivcontrol.extraEnv[0].name=SSL_CERT_DIR", "extraEnv"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := template(tc.values, "--set", tc.set)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one that names %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "0123456789") {
				t.Errorf("the error repeats a secret: %v", err)
			}
		})
	}
}

func TestPodSecurity(t *testing.T) {
	t.Parallel()
	for _, v := range variants(t) {
		for c, d := range all(t, render(t, v), "Deployment") {
			pod := d.Spec.Template.Spec
			if s := pod.SecurityContext; !s.RunAsNonRoot || s.RunAsUser == 0 || s.SeccompProfile.Type != "RuntimeDefault" {
				t.Errorf("%s %s: pod security context %+v", v, c, s)
			}
			if a := pod.AutomountServiceAccountToken; a == nil || *a {
				t.Errorf("%s %s: gets a service account token", v, c)
			}
			// Otherwise a release named "iv" injects variables such as IV_VALKEY_PORT.
			if l := pod.EnableServiceLinks; l == nil || *l {
				t.Errorf("%s %s: gets variables for every Service", v, c)
			}
			for _, k := range append(pod.InitContainers, pod.Containers...) {
				s := k.SecurityContext
				if s.AllowPrivilegeEscalation == nil || *s.AllowPrivilegeEscalation || !s.ReadOnlyRootFilesystem || s.Privileged ||
					!slices.Equal(s.Capabilities.Drop, []string{"ALL"}) || len(s.Capabilities.Add) > 0 {
					t.Errorf("%s %s/%s: security context %+v", v, c, k.Name, s)
				}
			}
			for _, vol := range pod.Volumes {
				if vol.EmptyDir == nil && vol.Secret == nil && vol.ConfigMap == nil {
					t.Errorf("%s %s: volume %s is no emptyDir, Secret or ConfigMap", v, c, vol.Name)
				}
			}
		}
	}
}

// Every Secret key a program can read, in every variant (B47, B53).
func TestSecretsPerProgram(t *testing.T) {
	t.Parallel()
	node := []string{"IV_NODE_KEY=iv-node/IV_NODE_KEY", "IV_KEY_PEPPER=iv-pepper/IV_KEY_PEPPER"}
	control := []string{"iv-admins/admin-keys.yaml", "IV_KEY_PEPPER=iv-pepper/IV_KEY_PEPPER"}
	valkey := []string{"IV_VALKEY_PASSWORD=iv-valkey/IV_VALKEY_PASSWORD", "IV_VALKEY_USERNAME=iv-valkey/IV_VALKEY_USERNAME"}
	tls := []string{"iv-tls/tls.crt", "iv-tls/tls.key"}
	join := func(lists ...[]string) []string { l := slices.Concat(lists...); slices.Sort(l); return l }
	db := []string{"IV_DATABASE_URL=iv-db/IV_DATABASE_URL"}

	want := map[string]map[string][]string{
		"minimal":   {"gateway": node, "ivcontrol": join(control, db, tls)},
		"plaintext": {"gateway": node, "ivcontrol": join(control, db)},
		"trial": {"gateway": node, "ratelimitd": node, "ivcontrol": join(control, []string{"PGPASSWORD=iv-db/POSTGRES_PASSWORD"}),
			"postgres": {"POSTGRES_PASSWORD=iv-db/POSTGRES_PASSWORD"}, "valkey": nil},
		"full": {"gateway": join(node, valkey, []string{"iv-tls/ca.crt"}), "ratelimitd": join(node, valkey, []string{"iv-tls/ca.crt"}),
			"ivcontrol": join(control, db, tls)},
	}
	for _, v := range variants(t) {
		objs := render(t, v)
		if s := all(t, objs, "Secret"); len(s) > 0 {
			t.Errorf("%s renders Secrets: %s", v, names(s))
		}
		deps := all(t, objs, "Deployment")
		if names(deps) != names(want[v]) {
			t.Errorf("%s: programs %s, want %s", v, names(deps), names(want[v]))
		}
		for c, d := range deps {
			var got []string
			pod := d.Spec.Template.Spec
			for _, k := range append(pod.InitContainers, pod.Containers...) {
				if len(k.EnvFrom) > 0 {
					t.Errorf("%s %s: envFrom hides which keys it reads", v, c)
				}
				for _, e := range k.Env {
					if r := e.ValueFrom.SecretKeyRef; r.Name != "" {
						got = append(got, e.Name+"="+r.Name+"/"+r.Key)
						if r.Optional != (r.Key == "IV_VALKEY_USERNAME") {
							t.Errorf("%s %s: %s optional = %v", v, c, r.Key, r.Optional)
						}
					}
				}
			}
			for _, vol := range pod.Volumes {
				if vol.Secret == nil {
					continue
				}
				if len(vol.Secret.Items) == 0 {
					t.Errorf("%s %s: mounts all of %s", v, c, vol.Secret.SecretName)
				}
				for _, i := range vol.Secret.Items {
					got = append(got, vol.Secret.SecretName+"/"+i.Key)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, join(want[v][c])) {
				t.Errorf("%s %s reads %v, want %v", v, c, got, want[v][c])
			}
		}
	}
}

func TestProbes(t *testing.T) {
	t.Parallel()
	for _, v := range variants(t) {
		for c, d := range all(t, render(t, v), "Deployment") {
			k := d.Spec.Template.Spec.Containers[0]
			switch c {
			case "gateway", "ratelimitd":
				if !slices.Contains(k.Args, "-health-listen=:8070") {
					t.Errorf("%s %s: args %v", v, c, k.Args)
				}
				// /healthz answers from the start; anything else would restart a node that waits for its first config.
				if l := k.LivenessProbe; l == nil || l.HTTPGet.Path != "/healthz" || l.HTTPGet.Port != "health" || k.StartupProbe != nil {
					t.Errorf("%s %s: liveness %+v, startup %+v", v, c, l, k.StartupProbe)
				}
				if r := k.ReadinessProbe; r == nil || r.HTTPGet.Path != "/readyz" || r.HTTPGet.Port != "health" {
					t.Errorf("%s %s: readiness %+v", v, c, r)
				}
			case "ivcontrol":
				scheme := "HTTPS"
				if slices.Contains(k.Args, "-allow-plaintext") {
					scheme = "HTTP"
				}
				for name, p := range map[string]*probe{"/healthz": k.LivenessProbe, "/readyz": k.ReadinessProbe} {
					if p == nil || p.HTTPGet.Path != name || p.HTTPGet.Port != "api" || p.HTTPGet.Scheme != scheme {
						t.Errorf("%s %s: probe %+v, want %s over %s", v, c, p, name, scheme)
					}
				}
				// It opens its ports only after the schema is up to date, which may wait for another ivcontrol.
				if s := k.StartupProbe; s == nil || s.PeriodSeconds*s.FailureThreshold < 300 {
					t.Errorf("%s %s: startup %+v", v, c, s)
				}
			default:
				if k.ReadinessProbe == nil {
					t.Errorf("%s %s: no readiness probe", v, c)
				}
			}
			ports := map[int]bool{}
			for _, p := range k.Ports {
				if ports[p.ContainerPort] {
					t.Errorf("%s %s: port %d twice", v, c, p.ContainerPort)
				}
				ports[p.ContainerPort] = true
			}
		}
	}
}

func TestTLS(t *testing.T) {
	t.Parallel()
	for v, tc := range map[string]struct {
		scheme string
		ca     bool
	}{"minimal": {"https", false}, "full": {"https", true}, "plaintext": {"http", false}, "trial": {"http", false}} {
		objs := render(t, v)
		deps, svcs := all(t, objs, "Deployment"), all(t, objs, "Service")
		control := deps["ivcontrol"].Spec.Template.Spec.Containers[0]
		if got := slices.Contains(control.Args, "-tls-cert=/etc/infinity-void/tls/tls.crt"); got != (tc.scheme == "https") {
			t.Errorf("%s: ivcontrol args %v", v, control.Args)
		}
		for _, c := range []string{"gateway", "ratelimitd"} {
			d, ok := deps[c]
			if !ok {
				continue
			}
			k := d.Spec.Template.Spec.Containers[0]
			if want := "-control-url=" + tc.scheme + "://" + svcs["ivcontrol"].Metadata.Name + ".apps.svc:8090"; !slices.Contains(k.Args, want) {
				t.Errorf("%s %s: args %v, want %s", v, c, k.Args, want)
			}
			if got := slices.Contains(k.Args, "-control-allow-plaintext"); got != (tc.scheme == "http") {
				t.Errorf("%s %s: plaintext allowed = %v", v, c, got)
			}
			// Only the file: Go still reads the image's /etc/ssl/certs, so public authorities stay trusted.
			e, ok := env(k, "SSL_CERT_FILE")
			if ok != tc.ca || (ok && e.Value != "/etc/infinity-void/control-ca/ca.crt") {
				t.Errorf("%s %s: SSL_CERT_FILE %+v, want it: %v", v, c, e, tc.ca)
			}
			if e, ok := env(k, "IV_VALKEY_TLS"); ok != (v == "full") || (ok && e.Value != "true") {
				t.Errorf("%s %s: IV_VALKEY_TLS %+v", v, c, e)
			}
		}
	}
}

// Every program trusts the extra authorities, in addition to the public ones.
func TestExtraCA(t *testing.T) {
	t.Parallel()
	for _, v := range variants(t) {
		for c, d := range all(t, render(t, v), "Deployment") {
			var maps []string
			for _, vol := range d.Spec.Template.Spec.Volumes {
				if vol.ConfigMap != nil {
					maps = append(maps, vol.ConfigMap.Name)
				}
			}
			// Without /etc/ssl/certs, Go would no longer read the public authorities.
			e, ok := env(d.Spec.Template.Spec.Containers[0], "SSL_CERT_DIR")
			if v == "full" {
				if !slices.Equal(maps, []string{"iv-extra-ca"}) || e.Value != "/etc/ssl/certs:/etc/infinity-void/extra-ca" {
					t.Errorf("%s %s: ConfigMaps %v, SSL_CERT_DIR %q", v, c, maps, e.Value)
				}
			} else if ok || len(maps) > 0 {
				t.Errorf("%s %s: ConfigMaps %v, SSL_CERT_DIR %q, want none", v, c, maps, e.Value)
			}
		}
	}
}

func TestNetworkPolicies(t *testing.T) {
	t.Parallel()
	ours := func(components ...string) []any {
		var l []any
		for _, c := range components {
			l = append(l, map[string]any{"podSelector": map[string]any{"matchLabels": map[string]any{
				"app.kubernetes.io/name": "infinity-void", "app.kubernetes.io/instance": "rel", component: c}}})
		}
		return l
	}
	edge := map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"team": "edge"}},
		"podSelector": map[string]any{"matchLabels": map[string]any{"app": "envoy"}}}
	office := map[string]any{"ipBlock": map[string]any{"cidr": "10.1.0.0/16"}}
	monitoring := []any{map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"team": "monitoring"}}}}
	anyone := []any(nil)

	// Program -> port -> who may connect. A port that isn't listed is closed.
	type access = map[string][]any
	for v, want := range map[string]map[string]access{
		"plaintext": {},
		"minimal":   {"gateway": {"http": anyone}, "ivcontrol": {"api": ours("gateway")}},
		"trial": {"gateway": {"http": anyone}, "ratelimitd": {}, "ivcontrol": {"api": ours("gateway", "ratelimitd")},
			"valkey": {"valkey": ours("gateway", "ratelimitd")}, "postgres": {"postgres": ours("ivcontrol")}},
		"full": {"gateway": {"http": anyone, "metrics": monitoring}, "ratelimitd": {"grpc": {edge}, "metrics": monitoring},
			"ivcontrol": {"api": append(ours("gateway", "ratelimitd"), office), "metrics": monitoring}},
	} {
		objs := render(t, v)
		policies, deps := all(t, objs, "NetworkPolicy"), all(t, objs, "Deployment")
		if names(policies) != names(want) {
			t.Errorf("%s: policies for %q, want %q", v, names(policies), names(want))
		}
		for c, p := range policies {
			if !slices.Equal(p.Spec.PolicyTypes, []string{"Ingress"}) {
				t.Errorf("%s %s: policyTypes %v", v, c, p.Spec.PolicyTypes)
			}
			open := map[string]bool{}
			for _, port := range deps[c].Spec.Template.Spec.Containers[0].Ports {
				open[port.Name] = true
			}
			got := access{}
			for _, r := range p.Spec.Ingress {
				if len(r.Ports) != 1 {
					t.Fatalf("%s %s: a rule with %d ports", v, c, len(r.Ports))
				}
				port := r.Ports[0].Port
				if !open[port] {
					t.Errorf("%s %s: port %q isn't a port of the container", v, c, port)
				}
				if len(r.From) == 0 && port != "http" {
					t.Errorf("%s %s: anyone may connect to %s", v, c, port)
				}
				got[port] = append(got[port], r.From...)
			}
			if !sameYAML(t, got, want[c]) {
				t.Errorf("%s %s: got %v, want %v", v, c, got, want[c])
			}
		}
	}
}

func sameYAML(t *testing.T, a, b any) bool {
	t.Helper()
	x, err1 := yaml.Marshal(a)
	y, err2 := yaml.Marshal(b)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	return bytes.Equal(x, y)
}

// Services, policies and budgets each select the pods of their own program and
// nothing else, and no selector changes with the version: Kubernetes refuses that.
func TestSelectorsAreStable(t *testing.T) {
	t.Parallel()
	for _, v := range variants(t) {
		objs := render(t, v)
		deps := all(t, objs, "Deployment")
		for _, kind := range []string{"Deployment", "Service", "NetworkPolicy", "PodDisruptionBudget"} {
			for c, o := range all(t, objs, kind) {
				sel := o.selector(t)
				if len(sel) != 3 || sel["app.kubernetes.io/name"] == "" || sel["app.kubernetes.io/instance"] != "rel" || sel[component] != c {
					t.Errorf("%s %s %s: selector %v", v, kind, c, sel)
				}
				for other, d := range deps {
					matches := true
					for k, val := range sel {
						matches = matches && d.Spec.Template.Metadata.Labels[k] == val
					}
					if matches != (other == c) {
						t.Errorf("%s %s %s: selects the pods of %s = %v", v, kind, c, other, matches)
					}
				}
			}
		}
		for c, s := range all(t, objs, "Service") {
			ports := map[string]bool{}
			for _, p := range deps[c].Spec.Template.Spec.Containers[0].Ports {
				ports[p.Name] = true
			}
			if len(s.Spec.Ports) != 1 || !ports[s.Spec.Ports[0].TargetPort] || s.Spec.Ports[0].TargetPort == "metrics" {
				t.Errorf("%s Service %s: ports %+v", v, c, s.Spec.Ports)
			}
		}
	}
}

func TestAvailability(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]map[string]int{ // replicas; -1 = left to the autoscaler
		"minimal": {"gateway": 2, "ivcontrol": 2},
		"trial":   {"gateway": 2, "ratelimitd": 2, "ivcontrol": 2},
		"full":    {"gateway": -1, "ratelimitd": 4, "ivcontrol": 3},
	} {
		objs := render(t, v)
		deps, budgets, scalers := all(t, objs, "Deployment"), all(t, objs, "PodDisruptionBudget"), all(t, objs, "HorizontalPodAutoscaler")
		if names(budgets) != names(want) {
			t.Errorf("%s: budgets for %q", v, names(budgets))
		}
		for c, replicas := range want {
			d, spec := deps[c], deps[c].Spec.Template.Spec
			if r := d.Spec.Replicas; (r == nil) != (replicas < 0) || (r != nil && *r != replicas) {
				t.Errorf("%s %s: replicas %v, want %d", v, c, r, replicas)
			}
			if budgets[c].Spec.MaxUnavailable != 1 {
				t.Errorf("%s %s: budget %+v", v, c, budgets[c].Spec.MaxUnavailable)
			}
			if u := d.Spec.Strategy.RollingUpdate.MaxUnavailable; u == nil || *u != 0 {
				t.Errorf("%s %s: a rolling update takes a pod away before its replacement is ready", v, c)
			}
			if s := spec.TopologySpreadConstraints; len(s) != 1 || s[0].TopologyKey != "kubernetes.io/hostname" ||
				s[0].WhenUnsatisfiable != "ScheduleAnyway" || !maps.Equal(s[0].LabelSelector.MatchLabels, d.selector(t)) {
				t.Errorf("%s %s: spread %+v", v, c, s)
			}
			if spec.TerminationGracePeriodSeconds != 30 || spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds != 5 {
				t.Errorf("%s %s: shutdown %d, %+v", v, c, spec.TerminationGracePeriodSeconds, spec.Containers[0].Lifecycle)
			}
		}
		hpa, ok := scalers["gateway"]
		if len(scalers) > 1 || ok != (v == "full") {
			t.Errorf("%s: autoscalers for %q", v, names(scalers))
		}
		if ok && (hpa.Spec.MinReplicas != 3 || hpa.Spec.MaxReplicas != 20 || hpa.Spec.ScaleTargetRef.Name != deps["gateway"].Metadata.Name ||
			hpa.Spec.Metrics[0].Resource.Target.AverageUtilization != 60) {
			t.Errorf("%s: autoscaler %+v", v, hpa.Spec)
		}
	}
}

func TestSettingsArrive(t *testing.T) {
	t.Parallel()
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		values string
		args   []string
		want   string
	}{
		{"minimal", nil, "ghcr.io/adarsh619/infinity-void:0.2.0"},
		{"minimal", []string{"--set", "image.tag=dev"}, "ghcr.io/adarsh619/infinity-void:dev"},
		{"full", nil, "registry.example.com/mirror/infinity-void@" + digest},
	} {
		for c, d := range all(t, render(t, tc.values, tc.args...), "Deployment") {
			if got := d.Spec.Template.Spec.Containers[0]; got.Image != tc.want || !slices.Equal(got.Command, []string{"/" + c}) {
				t.Errorf("%s: %v %s, want /%s %s", tc.values, got.Command, got.Image, c, tc.want)
			}
		}
	}

	objs := render(t, "full")
	deps, svcs := all(t, objs, "Deployment"), all(t, objs, "Service")
	for c, want := range map[string]struct{ typ, env string }{
		"gateway": {"LoadBalancer", "OTEL_EXPORTER_OTLP_ENDPOINT"}, "ratelimitd": {"NodePort", "A"}, "ivcontrol": {"NodePort", "A"}} {
		k := deps[c].Spec.Template.Spec.Containers[0]
		if _, ok := env(k, want.env); !ok || svcs[c].Spec.Type != want.typ || k.Resources["limits"]["memory"] != "512Mi" {
			t.Errorf("%s: env %v, service %s, resources %v", c, k.Env, svcs[c].Spec.Type, k.Resources)
		}
	}
	for c, want := range map[string][2]int{"gateway": {8000, 9000}, "ratelimitd": {8100, 9100}} {
		if p := deps[c].Spec.Template.Spec.Containers[0].Ports; p[0].ContainerPort != want[0] || p[1].ContainerPort != want[1] {
			t.Errorf("%s: ports %+v, want %v", c, p, want)
		}
	}
}

// Every file or directory a program is told to use is mounted, and it listens where its Service points.
func TestWiring(t *testing.T) {
	t.Parallel()
	for _, v := range variants(t) {
		objs := render(t, v)
		deps, svcs := all(t, objs, "Deployment"), all(t, objs, "Service")
		for c, d := range deps {
			k := d.Spec.Template.Spec.Containers[0]
			mounted := map[string]bool{}
			for _, m := range k.VolumeMounts {
				for _, vol := range d.Spec.Template.Spec.Volumes {
					if vol.Name != m.Name {
						continue
					}
					switch {
					case vol.Secret != nil:
						for _, i := range vol.Secret.Items {
							mounted[m.MountPath+"/"+i.Path] = true
						}
					case vol.ConfigMap != nil:
						for _, i := range vol.ConfigMap.Items {
							mounted[m.MountPath+"/"+i.Path] = true
						}
					default:
						mounted[m.MountPath] = true
					}
				}
			}
			used := map[string]bool{}
			for _, a := range k.Args {
				if _, path, ok := strings.Cut(a, "="); ok && strings.HasPrefix(path, "/") {
					used[path] = true
				}
			}
			if e, ok := env(k, "SSL_CERT_FILE"); ok {
				used[e.Value] = true
			}
			if e, ok := env(k, "SSL_CERT_DIR"); ok {
				_, dir, _ := strings.Cut(e.Value, ":")
				used[dir+"/ca.crt"] = true
			}
			if c == "postgres" { // the image's own directories
				used = map[string]bool{"/var/lib/postgresql": true, "/var/run/postgresql": true, "/tmp": true}
			}
			if names(used) != names(mounted) {
				t.Errorf("%s %s: uses %q, mounts %q", v, c, names(used), names(mounted))
			}
			if c == "postgres" || c == "valkey" {
				if u := d.Spec.Template.Spec.SecurityContext.RunAsUser; u != 999 {
					t.Errorf("%s %s: user %d isn't the image's", v, c, u)
				}
			}
		}

		control := deps["ivcontrol"].Spec.Template.Spec.Containers[0]
		if !slices.Contains(control.Args, "-listen=:8090") || !slices.Contains(control.Args, "-metrics-listen=:9090") ||
			control.Ports[0].ContainerPort != 8090 || control.Ports[1].ContainerPort != 9090 {
			t.Errorf("%s ivcontrol: args %v, ports %v", v, control.Args, control.Ports)
		}
		ports := map[string]int{"gateway": 80, "ratelimitd": 8081, "ivcontrol": 8090, "valkey": 6379, "postgres": 5432}
		if v == "full" {
			ports["ratelimitd"] = 8100
		}
		for c, s := range svcs {
			if s.Spec.Ports[0].Port != ports[c] {
				t.Errorf("%s Service %s: port %d, want %d", v, c, s.Spec.Ports[0].Port, ports[c])
			}
		}
		if e, _ := env(control, "IV_DATABASE_URL"); v == "trial" &&
			e.Value != "postgres://ivcontrol@"+svcs["postgres"].Metadata.Name+":5432/ivcontrol?sslmode=disable" {
			t.Errorf("%s: IV_DATABASE_URL %q", v, e.Value)
		}
		// Otherwise Kubernetes replaces the client's address with a node's, and per-IP limits hit everyone at once.
		want := ""
		if v == "full" {
			want = "Local"
		}
		if got := svcs["gateway"].Spec.ExternalTrafficPolicy; got != want {
			t.Errorf("%s: externalTrafficPolicy %q, want %q", v, got, want)
		}
	}
}

// Helm accepts release names that Kubernetes doesn't accept everywhere.
func TestReleaseNames(t *testing.T) {
	t.Parallel()
	out, err := helm("template", "my.true", chartDir, "--namespace", "1234", "--values", "values/trial.yaml", "--set-string", "secrets.pepper=12345")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "name: my.") || strings.Contains(out, "namespace: 1234\n") || strings.Contains(out, "name: 12345,") ||
		strings.Contains(out, "instance: my.true\n") {
		t.Error("a name with a dot, or a value that YAML reads as a number")
	}
	if _, err := helm("template", "1234", chartDir, "--values", "values/trial.yaml"); err == nil || !strings.Contains(err.Error(), "must start with a letter") {
		t.Errorf("release 1234: %v", err)
	}
}

// Kubernetes limits a Service's name to 63 characters, and Helm a release's to 53.
func TestLongReleaseName(t *testing.T) {
	t.Parallel()
	out, err := helm("template", strings.Repeat("r", 53), chartDir, "--values", "values/trial.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for dec := yaml.NewDecoder(strings.NewReader(out)); ; {
		var o object
		if err := dec.Decode(&o); err != nil {
			break
		}
		if n := o.Metadata.Name; len(n) > 63 || strings.HasSuffix(n, "-") {
			t.Errorf("%s: name %q has %d characters", o.Kind, n, len(n))
		}
	}
}

func TestLint(t *testing.T) {
	t.Parallel()
	var docs strings.Builder
	for _, v := range variants(t) {
		if out, err := helm("lint", "--strict", chartDir, "--values", "values/"+v+".yaml"); err != nil {
			t.Errorf("%s: %v\n%s", v, err, out)
		}
		out, err := renderOnce(v)
		if err != nil {
			t.Fatal(err)
		}
		docs.WriteString("---\n" + out)
	}
	for _, version := range []string{"1.30.0", "1.37.0"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("docker", "run", "--rm", "-i", kubeconform, "-strict", "-summary", "-kubernetes-version", version, "-")
			cmd.Stdin = strings.NewReader(docs.String())
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}
