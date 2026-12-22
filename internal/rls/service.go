package rls

import (
	"context"
	"math"
	"strings"
	"time"

	commonv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	rlsv3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

// MaxRequestBytes is the gRPC receive limit to serve Service with.
const MaxRequestBytes = 64 << 10

const (
	maxDescriptors = 64
	maxEntries     = 16
	maxPartLen     = 256 // bytes, per key and per value
)

var protoUnits = map[string]rlsv3.RateLimitResponse_RateLimit_Unit{
	"second": rlsv3.RateLimitResponse_RateLimit_SECOND,
	"minute": rlsv3.RateLimitResponse_RateLimit_MINUTE,
	"hour":   rlsv3.RateLimitResponse_RateLimit_HOUR,
	"day":    rlsv3.RateLimitResponse_RateLimit_DAY,
}

// Service implements Envoy's rate-limit service (rls.proto v3).
type Service struct {
	rlsv3.UnimplementedRateLimitServiceServer
	cur func() *Config
	lim limiter.Limiter
	h   *keyhash.Hasher
	m   *obs.Metrics
}

// NewService serves the config cur returns, read once per request. m may be nil.
func NewService(cur func() *Config, lim limiter.Limiter, h *keyhash.Hasher, m *obs.Metrics) *Service {
	return &Service{cur: cur, lim: lim, h: h, m: m}
}

// ShouldRateLimit decides every descriptor in req. Descriptors before an
// over-limit one still spend their quota, as in envoyproxy/ratelimit.
// Per-descriptor limit overrides are ignored: the config is the authority.
func (s *Service) ShouldRateLimit(ctx context.Context, req *rlsv3.RateLimitRequest) (*rlsv3.RateLimitResponse, error) {
	start := time.Now()
	cfg := s.cur()
	domain := req.GetDomain()
	label := domain
	if _, known := cfg.Domains[domain]; !known {
		label = "unknown" // request values must not mint metric series
	}
	defer func() { s.m.RLSDuration(ctx, label, time.Since(start)) }()

	if err := validate(req); err != nil {
		s.m.RLSRequest(ctx, label, "invalid")
		return nil, err
	}
	resp := &rlsv3.RateLimitResponse{OverallCode: rlsv3.RateLimitResponse_OK}
	for _, d := range req.GetDescriptors() {
		if err := ctx.Err(); err != nil { // nobody is waiting: don't sit out more store timeouts
			s.m.RLSRequest(ctx, label, "canceled")
			return nil, status.FromContextError(err).Err()
		}
		st, err := s.decide(ctx, cfg, domain, label, d, req.GetHitsAddend())
		if err != nil {
			s.m.RLSRequest(ctx, label, "error")
			return nil, status.Error(codes.Unavailable, "rate limiter unavailable")
		}
		if st.Code == rlsv3.RateLimitResponse_OVER_LIMIT {
			resp.OverallCode = st.Code
		}
		resp.Statuses = append(resp.Statuses, st)
	}
	s.m.RLSRequest(ctx, label, strings.ToLower(resp.OverallCode.String()))
	return resp, nil
}

func (s *Service) decide(ctx context.Context, cfg *Config, domain, label string, d *commonv3.RateLimitDescriptor, hits uint32) (*rlsv3.RateLimitResponse_DescriptorStatus, error) {
	entries := make([]Entry, 0, len(d.GetEntries()))
	for _, e := range d.GetEntries() {
		entries = append(entries, Entry{e.GetKey(), e.GetValue()})
	}
	st := &rlsv3.RateLimitResponse_DescriptorStatus{Code: rlsv3.RateLimitResponse_OK}
	l := cfg.Match(domain, entries)
	if l == nil {
		s.m.RLSDescriptor(ctx, label, "none", "no_match")
		return st, nil
	}
	if l.Unlimited {
		s.m.RLSDescriptor(ctx, label, "none", "ok")
		return st, nil
	}

	cost := int64(hits) // 0 = unset; the limiter counts it as 1
	if h := d.GetHitsAddend(); h != nil {
		cost = int64(min(h.GetValue(), math.MaxInt64)) // unclamped, a huge value would turn negative and cost 1
	}
	// Envoy giving up must not abort a half-done store call, which has its own timeout.
	dec, err := s.lim.Allow(context.WithoutCancel(ctx), BucketKey(s.h, domain, entries), l.Policy, cost)
	if err != nil {
		return nil, err
	}

	outcome := "ok"
	switch {
	case !dec.Allowed && l.Policy.Shadow:
		outcome = "shadow_over_limit"
	case !dec.Allowed:
		outcome = "over_limit"
		st.Code = rlsv3.RateLimitResponse_OVER_LIMIT
	case dec.Remaining < 0:
		outcome = "fail_open"
	}
	s.m.RLSDescriptor(ctx, label, l.Policy.Name, outcome)

	// Envoy may turn these into X-RateLimit-* headers, so leave them out when
	// the limit isn't enforced or the counters are unknown (store down).
	if outcome != "shadow_over_limit" && dec.Remaining >= 0 {
		st.CurrentLimit = &rlsv3.RateLimitResponse_RateLimit{
			Name: l.Policy.Name, RequestsPerUnit: l.RequestsPerUnit, Unit: protoUnits[l.Unit],
		}
		st.LimitRemaining = uint32(min(dec.Remaining, math.MaxUint32))
		st.DurationUntilReset = durationpb.New(dec.ResetAfter)
	}
	return st, nil
}

// validate bounds the work one request can cause, before any limiter call.
func validate(req *rlsv3.RateLimitRequest) error {
	if req.GetDomain() == "" {
		return status.Error(codes.InvalidArgument, "domain is required")
	}
	if n := len(req.GetDescriptors()); n > maxDescriptors {
		return status.Errorf(codes.InvalidArgument, "%d descriptors, at most %d allowed", n, maxDescriptors)
	}
	for i, d := range req.GetDescriptors() {
		if d.GetIsNegativeHits() {
			return status.Errorf(codes.InvalidArgument, "descriptors[%d]: is_negative_hits is not supported", i)
		}
		// An explicit 0 means "check without counting" to Envoy. The limiter can't
		// do that yet, and charging 1 instead would drain budgets silently.
		if h := d.GetHitsAddend(); h != nil && h.GetValue() == 0 {
			return status.Errorf(codes.InvalidArgument, "descriptors[%d]: hits_addend 0 (check only) is not supported", i)
		}
		if n := len(d.GetEntries()); n > maxEntries {
			return status.Errorf(codes.InvalidArgument, "descriptors[%d]: %d entries, at most %d allowed", i, n, maxEntries)
		}
		for j, e := range d.GetEntries() {
			for _, part := range []string{e.GetKey(), e.GetValue()} {
				if len(part) > maxPartLen || strings.Contains(part, "\x00") { // NUL separates BucketKey's parts
					return status.Errorf(codes.InvalidArgument, "descriptors[%d].entries[%d]: key and value must be at most %d bytes with no NUL", i, j, maxPartLen)
				}
			}
		}
	}
	return nil
}
