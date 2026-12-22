package rls

import (
	"context"
	"errors"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	commonv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	rlsv3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

const (
	ok   = rlsv3.RateLimitResponse_OK
	over = rlsv3.RateLimitResponse_OVER_LIMIT
)

// stub returns a fixed decision and records its calls.
type stub struct {
	d     limiter.Decision
	err   error
	calls int
	cost  int64
	key   string
	p     limiter.Policy
	ctx   error
	hook  func() // runs before ctx is read
}

func (s *stub) Allow(ctx context.Context, key string, p limiter.Policy, cost int64) (limiter.Decision, error) {
	if s.hook != nil {
		s.hook()
	}
	s.calls, s.cost, s.key, s.p, s.ctx = s.calls+1, cost, key, p, ctx.Err()
	return s.d, s.err
}

func testHasher(t *testing.T) *keyhash.Hasher {
	t.Helper()
	h, err := keyhash.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func service(t *testing.T, c *Config, l limiter.Limiter) (*Service, *sdkmetric.ManualReader) {
	t.Helper()
	r := sdkmetric.NewManualReader()
	m, err := obs.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(r)))
	if err != nil {
		t.Fatal(err)
	}
	return NewService(func() *Config { return c }, l, testHasher(t), m), r
}

// counts returns a counter's series as "k=v,k=v" -> value.
func counts(t *testing.T, r *sdkmetric.ManualReader, name string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				var parts []string
				for _, kv := range dp.Attributes.ToSlice() {
					parts = append(parts, string(kv.Key)+"="+kv.Value.String())
				}
				out[strings.Join(parts, ",")] = dp.Value
			}
		}
	}
	return out
}

// desc builds a descriptor from key, value pairs.
func desc(kv ...string) *commonv3.RateLimitDescriptor {
	d := &commonv3.RateLimitDescriptor{}
	for i := 0; i < len(kv); i += 2 {
		d.Entries = append(d.Entries, &commonv3.RateLimitDescriptor_Entry{Key: kv[i], Value: kv[i+1]})
	}
	return d
}

func request(ds ...*commonv3.RateLimitDescriptor) *rlsv3.RateLimitRequest {
	return &rlsv3.RateLimitRequest{Domain: "d", Descriptors: ds}
}

func call(t *testing.T, s *Service, req *rlsv3.RateLimitRequest) *rlsv3.RateLimitResponse {
	t.Helper()
	resp, err := s.ShouldRateLimit(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Statuses) != len(req.Descriptors) {
		t.Fatalf("%d statuses for %d descriptors", len(resp.Statuses), len(req.Descriptors))
	}
	return resp
}

// perHour refills far too slowly to matter during a test.
func perHour(t *testing.T, node string) *Config {
	t.Helper()
	return mustLoad(t, write(t, descriptors(node)))
}

func TestServiceLimits(t *testing.T) {
	s, r := service(t, perHour(t, "{key: ip, rate_limit: {unit: hour, requests_per_unit: 2}}"), local.New(nil))
	for i, want := range []struct {
		code      rlsv3.RateLimitResponse_Code
		remaining uint32
	}{{ok, 1}, {ok, 0}, {over, 0}} {
		resp := call(t, s, request(desc("ip", "10.0.0.1")))
		st := resp.Statuses[0]
		if resp.OverallCode != want.code || st.Code != want.code || st.LimitRemaining != want.remaining {
			t.Fatalf("call %d: %v, want %v remaining %d", i+1, resp, want.code, want.remaining)
		}
		if l := st.CurrentLimit; l.GetName() != "rls.d.ip" || l.GetRequestsPerUnit() != 2 || l.GetUnit() != rlsv3.RateLimitResponse_RateLimit_HOUR {
			t.Fatalf("call %d: current_limit = %v", i+1, l)
		}
		if st.DurationUntilReset.AsDuration() <= 0 {
			t.Fatalf("call %d: duration_until_reset = %v", i+1, st.DurationUntilReset)
		}
	}
	if resp := call(t, s, request(desc("ip", "10.0.0.2"))); resp.OverallCode != ok {
		t.Fatalf("another value shares the bucket: %v", resp)
	}
	if got := counts(t, r, "iv_rls_requests_total"); got["code=ok,domain=d"] != 3 || got["code=over_limit,domain=d"] != 1 {
		t.Errorf("iv_rls_requests_total = %v", got)
	}
	if got := counts(t, r, "iv_rls_descriptors_total"); got["domain=d,outcome=ok,policy=rls.d.ip"] != 3 || got["domain=d,outcome=over_limit,policy=rls.d.ip"] != 1 {
		t.Errorf("iv_rls_descriptors_total = %v", got)
	}
}

func TestServiceUnits(t *testing.T) {
	for unit, want := range map[string]rlsv3.RateLimitResponse_RateLimit_Unit{
		"second": rlsv3.RateLimitResponse_RateLimit_SECOND, "minute": rlsv3.RateLimitResponse_RateLimit_MINUTE,
		"hour": rlsv3.RateLimitResponse_RateLimit_HOUR, "day": rlsv3.RateLimitResponse_RateLimit_DAY,
	} {
		s, _ := service(t, perHour(t, "{key: k, rate_limit: {unit: "+unit+", requests_per_unit: 1}}"), local.New(nil))
		if got := call(t, s, request(desc("k", "v"))).Statuses[0].CurrentLimit.GetUnit(); got != want {
			t.Errorf("%s: got %v", unit, got)
		}
	}
}

// A shadow deny looks like no limit at all: Envoy can turn current_limit into
// X-RateLimit-* headers, and clients must not see a limit nobody enforces.
func TestServiceShadow(t *testing.T) {
	s, r := service(t, perHour(t, "{key: k, shadow_mode: true, rate_limit: {unit: hour, requests_per_unit: 1}}"), local.New(nil))
	if st := call(t, s, request(desc("k", "v"))).Statuses[0]; st.CurrentLimit == nil {
		t.Fatalf("allowed shadow request: %v, want its current_limit", st)
	}
	resp := call(t, s, request(desc("k", "v")))
	if st := resp.Statuses[0]; resp.OverallCode != ok || st.Code != ok || st.CurrentLimit != nil {
		t.Fatalf("shadow deny: %v, want a bare OK", resp)
	}
	if got := counts(t, r, "iv_rls_descriptors_total"); got["domain=d,outcome=shadow_over_limit,policy=rls.d.k"] != 1 {
		t.Errorf("iv_rls_descriptors_total = %v", got)
	}
}

func TestServiceMixed(t *testing.T) {
	const one = "rate_limit: {unit: hour, requests_per_unit: 1}"
	s, _ := service(t, perHour(t, "{key: a, "+one+"}, {key: b, "+one+"}"), local.New(nil))
	call(t, s, request(desc("b", "1")))
	resp := call(t, s, request(desc("nope", "1"), desc("b", "1"), desc("a", "1")))
	if resp.OverallCode != over {
		t.Errorf("overall = %v, want OVER_LIMIT", resp.OverallCode)
	}
	if st := resp.Statuses; st[0].Code != ok || st[0].CurrentLimit != nil || st[1].Code != over || st[2].Code != ok || st[2].CurrentLimit == nil {
		t.Errorf("statuses out of order: %v", st)
	}
}

func TestServiceUnlimited(t *testing.T) {
	l := &stub{}
	s, r := service(t, perHour(t, "{key: k, rate_limit: {unlimited: true}}"), l)
	if resp := call(t, s, request(desc("k", "v"))); resp.OverallCode != ok || resp.Statuses[0].CurrentLimit != nil || l.calls != 0 {
		t.Fatalf("%v after %d limiter calls, want a bare OK after 0", resp, l.calls)
	}
	if got := counts(t, r, "iv_rls_descriptors_total"); got["domain=d,outcome=ok,policy=none"] != 1 {
		t.Errorf("iv_rls_descriptors_total = %v", got)
	}
}

// Request values must never become labels: anyone could mint new series.
func TestServiceUnknownDomain(t *testing.T) {
	s, r := service(t, mustLoad(t, example), &stub{})
	req := request(desc("remote_address", "10.0.0.1"))
	req.Domain = "attacker"
	if resp := call(t, s, req); resp.OverallCode != ok || resp.Statuses[0].Code != ok {
		t.Fatalf("got %v", resp)
	}
	if got := counts(t, r, "iv_rls_requests_total"); len(got) != 1 || got["code=ok,domain=unknown"] != 1 {
		t.Errorf("iv_rls_requests_total = %v", got)
	}
	if got := counts(t, r, "iv_rls_descriptors_total"); len(got) != 1 || got["domain=unknown,outcome=no_match,policy=none"] != 1 {
		t.Errorf("iv_rls_descriptors_total = %v", got)
	}
}

func TestServiceCost(t *testing.T) {
	u64 := func(n uint64) *wrapperspb.UInt64Value { return wrapperspb.UInt64(n) }
	for name, tc := range map[string]struct {
		request    uint32
		descriptor *wrapperspb.UInt64Value
		want       uint32 // remaining, from a burst of 5
		code       rlsv3.RateLimitResponse_Code
	}{
		"unset":                   {0, nil, 4, ok},
		"request":                 {2, nil, 3, ok},
		"descriptor wins":         {2, u64(3), 2, ok},
		"over int64 is not cheap": {0, u64(math.MaxUint64), 0, over},
	} {
		s, _ := service(t, perHour(t, "{key: k, rate_limit: {unit: hour, requests_per_unit: 5}}"), local.New(nil))
		d := desc("k", "v")
		d.HitsAddend = tc.descriptor
		req := request(d)
		req.HitsAddend = tc.request
		if st := call(t, s, req).Statuses[0]; st.Code != tc.code || st.LimitRemaining != tc.want {
			t.Errorf("%s: %v, want %v remaining %d", name, st, tc.code, tc.want)
		}
	}
}

func TestServiceRejectsOversized(t *testing.T) {
	many := func(n int) []*commonv3.RateLimitDescriptor {
		out := make([]*commonv3.RateLimitDescriptor, n)
		for i := range out {
			out[i] = desc("k", "v")
		}
		return out
	}
	checkOnly := desc("k", "v")
	checkOnly.HitsAddend = wrapperspb.UInt64(0)
	negative := desc("k", "v")
	negative.IsNegativeHits = true
	bad := map[string]*rlsv3.RateLimitRequest{
		"65 descriptors": request(many(65)...),
		"17 entries":     request(desc(strings.Split(strings.Repeat("k,v,", 17), ",")[:34]...)),
		"negative hits":  request(negative),
		"zero hits":      request(checkOnly),
		"no domain":      {Descriptors: many(1)},
		"bad after good": request(desc("k", "v"), negative),
	}
	l := &stub{d: limiter.Decision{Allowed: true}}
	s, r := service(t, perHour(t, "{key: k, "+limit+"}"), l)
	for name, req := range bad {
		if _, err := s.ShouldRateLimit(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
	if l.calls != 0 {
		t.Errorf("limiter called %d times for invalid requests", l.calls)
	}
	if got := counts(t, r, "iv_rls_requests_total"); got["code=invalid,domain=d"] != 5 || got["code=invalid,domain=unknown"] != 1 {
		t.Errorf("iv_rls_requests_total = %v", got)
	}
	// The limits themselves are allowed.
	atLimit := request(many(64)...)
	atLimit.Descriptors[0] = desc(strings.Split(strings.Repeat("k,v,", 16), ",")[:32]...)
	call(t, s, atLimit)
}

func TestServiceStoreFailure(t *testing.T) {
	c := perHour(t, "{key: k, "+limit+"}")
	for name, tc := range map[string]struct {
		allowed bool
		code    rlsv3.RateLimitResponse_Code
		outcome string
	}{"fail open": {true, ok, "fail_open"}, "fail closed": {false, over, "over_limit"}} {
		s, r := service(t, c, &stub{d: limiter.Decision{Allowed: tc.allowed, Limit: 10, Remaining: -1}})
		// Unknown counters: no current_limit, so no made-up "0 remaining".
		if resp := call(t, s, request(desc("k", "v"))); resp.OverallCode != tc.code || resp.Statuses[0].CurrentLimit != nil {
			t.Errorf("%s: %v", name, resp)
		}
		if got := counts(t, r, "iv_rls_descriptors_total"); got["domain=d,outcome="+tc.outcome+",policy=rls.d.k"] != 1 {
			t.Errorf("%s: iv_rls_descriptors_total = %v", name, got)
		}
	}
	s, r := service(t, c, &stub{err: errors.New("secret detail")})
	_, err := s.ShouldRateLimit(context.Background(), request(desc("k", "v")))
	if status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), "secret") {
		t.Errorf("limiter error: %v, want Unavailable without the cause", err)
	}
	if got := counts(t, r, "iv_rls_requests_total"); got["code=error,domain=d"] != 1 {
		t.Errorf("iv_rls_requests_total = %v", got)
	}
}

func TestServiceRemainingClamp(t *testing.T) {
	s, _ := service(t, perHour(t, "{key: k, "+limit+"}"), &stub{d: limiter.Decision{Allowed: true, Remaining: 1 << 40}})
	if got := call(t, s, request(desc("k", "v"))).Statuses[0].LimitRemaining; got != math.MaxUint32 {
		t.Errorf("limit_remaining = %d, want MaxUint32", got)
	}
}

// One request must use one config, even if a reload lands halfway.
func TestServiceSnapshotPerRequest(t *testing.T) {
	c := perHour(t, "{key: k, "+limit+"}")
	var reads atomic.Int64
	s := NewService(func() *Config { reads.Add(1); return c }, local.New(nil), testHasher(t), nil) // nil metrics are allowed
	call(t, s, request(desc("k", "1"), desc("k", "2"), desc("k", "3")))
	if reads.Load() != 1 {
		t.Errorf("config read %d times, want 1", reads.Load())
	}
}

func TestServiceOverrideIgnored(t *testing.T) {
	s, _ := service(t, perHour(t, "{key: k, "+limit+"}"), local.New(nil))
	d := desc("k", "v")
	d.Limit = &commonv3.RateLimitDescriptor_RateLimitOverride{RequestsPerUnit: 1000, Unit: typev3.RateLimitUnit_SECOND}
	if l := call(t, s, request(d)).Statuses[0].CurrentLimit; l.GetRequestsPerUnit() != 10 {
		t.Errorf("current_limit = %v, want the config's 10", l)
	}
}

func TestServiceLimiterCall(t *testing.T) {
	l := &stub{d: limiter.Decision{Allowed: true, ResetAfter: time.Minute, RetryAfter: time.Hour}}
	c := perHour(t, "{key: ip, "+limit+"}")
	s, _ := service(t, c, l)
	st := call(t, s, request(desc("ip", "10.0.0.1"))).Statuses[0]
	if want := BucketKey(testHasher(t), "d", []Entry{{"ip", "10.0.0.1"}}); l.key != want || l.p != c.Domains["d"][0].Limit.Policy {
		t.Errorf("Allow(%q, %+v), want the hashed key and the config policy", l.key, l.p)
	}
	if got := st.DurationUntilReset.AsDuration(); got != time.Minute {
		t.Errorf("duration_until_reset = %v, want ResetAfter", got)
	}
}

// Envoy hanging up lets the running store call finish, then stops the rest:
// 64 descriptors against a dead Valkey must not all wait out its timeout.
func TestServiceStopsWhenClientGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	l := &stub{d: limiter.Decision{Allowed: true}, hook: cancel}
	s, r := service(t, perHour(t, "{key: k, "+limit+"}"), l)
	_, err := s.ShouldRateLimit(ctx, request(desc("k", "1"), desc("k", "2"), desc("k", "3")))
	if status.Code(err) != codes.Canceled || l.calls != 1 || l.ctx != nil {
		t.Fatalf("err %v after %d calls, call saw %v; want Canceled, 1, nil", err, l.calls, l.ctx)
	}
	if got := counts(t, r, "iv_rls_requests_total"); got["code=canceled,domain=d"] != 1 {
		t.Errorf("iv_rls_requests_total = %v", got)
	}
}

func TestServiceDurationLabel(t *testing.T) {
	s, r := service(t, perHour(t, "{key: k, "+limit+"}"), &stub{})
	req := request(desc("k", "v"))
	req.Domain = "attacker"
	call(t, s, req)
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if h, isHist := m.Data.(metricdata.Histogram[float64]); isHist && m.Name == "iv_rls_request_duration_seconds" {
			if v, _ := h.DataPoints[0].Attributes.Value("domain"); v.AsString() != "unknown" {
				t.Errorf("domain label = %q, want unknown", v.AsString())
			}
			return
		}
	}
	t.Error("no duration recorded")
}

// connect serves c over an in-memory connection with the production options.
func connect(t *testing.T, c *Config) (*grpc.ClientConn, context.Context) {
	t.Helper()
	s, _ := service(t, c, local.New(nil))
	ln := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(ServerOptions()...)
	rlsv3.RegisterRateLimitServiceServer(srv, s)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///buf", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return conn, ctx
}

// Envoy lets a request through when this call errors, so no descriptor value,
// which clients control, may cause an error: it must be limited like any other.
func TestServiceHostileValuesStillLimited(t *testing.T) {
	conn, ctx := connect(t, perHour(t, "{key: k, rate_limit: {unit: hour, requests_per_unit: 1}}"))
	for name, v := range map[string]string{
		"plain":         "v",
		"empty":         "",
		"60 KiB":        strings.Repeat("v", 60<<10), // Envoy's default header limit
		"NUL":           "a\x00b",
		"invalid UTF-8": "a\xff\xfeb",
	} {
		// The same value in many descriptors, as when several rules use one header.
		var ds []*commonv3.RateLimitDescriptor
		for range 40 {
			ds = append(ds, desc("other", v))
		}
		req := request(append(ds, desc("k", v))...)
		for i, want := range []rlsv3.RateLimitResponse_Code{ok, over} {
			resp := &rlsv3.RateLimitResponse{}
			// Go's own marshaller refuses invalid UTF-8; Envoy's doesn't.
			err := conn.Invoke(ctx, rlsv3.RateLimitService_ShouldRateLimit_FullMethodName, req, resp, grpc.ForceCodec(envoyCodec{}))
			if err != nil || resp.OverallCode != want {
				t.Errorf("%s, call %d: %v, %v, want %v", name, i+1, resp.GetOverallCode(), err, want)
			}
		}
	}
}

// envoyCodec marshals like Envoy: string bytes go out as they are.
type envoyCodec struct{}

func (envoyCodec) Name() string { return "proto" }

func (envoyCodec) Unmarshal(b []byte, v any) error { return proto.Unmarshal(b, v.(proto.Message)) }

func (envoyCodec) Marshal(v any) ([]byte, error) {
	str := func(b []byte, n protowire.Number, s string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), s)
	}
	req := v.(*rlsv3.RateLimitRequest)
	out := str(nil, 1, req.Domain)
	for _, d := range req.Descriptors {
		var desc []byte
		for _, e := range d.Entries {
			desc = str(desc, 1, string(str(str(nil, 1, e.Key), 2, e.Value)))
		}
		out = str(out, 2, string(desc))
	}
	return out, nil
}
