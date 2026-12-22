package rls

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/Adarsh619/infinity-void/internal/obs"
)

func newHolder(t *testing.T, yaml string) (h *Holder, path string, r *sdkmetric.ManualReader, logs *bytes.Buffer) {
	t.Helper()
	r = sdkmetric.NewManualReader()
	m, err := obs.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(r)))
	if err != nil {
		t.Fatal(err)
	}
	path, logs = write(t, yaml), &bytes.Buffer{}
	h, err = NewHolder(path, m, slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return h, path, r, logs
}

func rewrite(t *testing.T, path, yaml string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNewHolderBadConfig(t *testing.T) {
	if _, err := NewHolder(write(t, "nope: 1\n"), nil, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("want an error")
	}
}

func TestHolderReloadSwaps(t *testing.T) {
	h, path, r, _ := newHolder(t, descriptors("{key: k, "+limit+"}"))
	rewrite(t, path, descriptors("{key: k, rate_limit: {unit: second, requests_per_unit: 99}}"))
	if restart, err := h.Reload(); err != nil || len(restart) != 0 {
		t.Fatalf("restart=%v err=%v, want none", restart, err)
	}
	if got := h.Current().Domains["d"][0].Limit.RequestsPerUnit; got != 99 {
		t.Errorf("requests_per_unit = %d, want 99", got)
	}
	if got := counts(t, r, "iv_config_reloads_total"); got["result=success"] != 1 {
		t.Errorf("reloads = %v", got)
	}
}

func TestHolderBadReloadKeepsOld(t *testing.T) {
	h, path, r, logs := newHolder(t, descriptors("{key: k, "+limit+"}"))
	before := h.Current()
	rewrite(t, path, "domains: [")
	if _, err := h.Reload(); err == nil {
		t.Fatal("want an error")
	}
	if h.Current() != before {
		t.Error("a failed reload replaced the config")
	}
	if got := counts(t, r, "iv_config_reloads_total"); got["result=failure"] != 1 {
		t.Errorf("reloads = %v", got)
	}
	if !strings.Contains(logs.String(), `"level":"ERROR"`) {
		t.Errorf("log = %q, want the failure", logs)
	}
}

// Restart-only fields keep their running values; the rest still applies.
func TestHolderRestartRequired(t *testing.T) {
	h, path, _, logs := newHolder(t, descriptors("{key: k, "+limit+"}"))
	next := strings.Replace(descriptors("{key: k2, "+limit+"}"), "v:6379", "other:6379", 1)
	rewrite(t, path, "grpc_listen: ':9000'\nmetrics_listen: ':9001'\nstore_timeout: 9ms\n"+next)
	restart, err := h.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(restart, " "); got != "grpc_listen metrics_listen valkey_addr store_timeout" {
		t.Errorf("restart = %q", got)
	}
	c := h.Current()
	if c.GRPCListen != ":8081" || c.MetricsListen != "" || c.ValkeyAddr != "v:6379" || c.StoreTimeout != 5*time.Millisecond {
		t.Errorf("running values changed: %+v", c)
	}
	if c.Domains["d"][0].Key != "k2" {
		t.Error("the reloadable part was not applied")
	}
	if !strings.Contains(logs.String(), "restart required") {
		t.Errorf("log = %q, want a restart warning", logs)
	}
}

// Apply is Reload for a config that didn't come from a file (Phase 4b).
func TestHolderApply(t *testing.T) {
	parse := func(yaml string) *Config {
		t.Helper()
		c, err := Parse([]byte(yaml))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	r, logs := sdkmetric.NewManualReader(), &bytes.Buffer{}
	m, err := obs.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(r)))
	if err != nil {
		t.Fatal(err)
	}
	h := NewHolderWith(parse(descriptors("{key: k, "+limit+"}")), m, slog.New(slog.NewJSONHandler(logs, nil)))
	if h.Current().Domains["d"][0].Key != "k" {
		t.Fatalf("first config = %+v", h.Current())
	}
	next := strings.Replace(descriptors("{key: k2, "+limit+"}"), "v:6379", "other:6379", 1)
	restart := h.Apply(parse("grpc_listen: ':9000'\nmetrics_listen: ':9001'\nstore_timeout: 9ms\n" + next))
	if got := strings.Join(restart, " "); got != "grpc_listen metrics_listen valkey_addr store_timeout" {
		t.Errorf("restart = %q", got)
	}
	c := h.Current()
	if c.GRPCListen != ":8081" || c.MetricsListen != "" || c.ValkeyAddr != "v:6379" || c.StoreTimeout != 5*time.Millisecond {
		t.Errorf("running values changed: %+v", c)
	}
	if c.Domains["d"][0].Key != "k2" {
		t.Error("the new limits were not applied")
	}
	if restart := h.Apply(parse(descriptors("{key: k3, " + limit + "}"))); len(restart) != 0 {
		t.Errorf("back to the running values: restart = %v", restart)
	}
	if got := counts(t, r, "iv_config_reloads_total"); got["result=success"] != 2 {
		t.Errorf("reloads = %v", got)
	}
}
