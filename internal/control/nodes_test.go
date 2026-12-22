//go:build integration

package control

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/node"
)

func addKey(t *testing.T, s *Store, id string) {
	t.Helper()
	if _, err := s.AddKey(context.Background(), "alice", id, "acme", fmt.Sprintf("%x", sha256.Sum256([]byte(id)))); err != nil {
		t.Fatal(err)
	}
}

func activate(t *testing.T, s *Store, kind string, version, expected int64) {
	t.Helper()
	if _, err := s.Activate(context.Background(), "alice", kind, version, expected); err != nil {
		t.Fatal(err)
	}
}

func snapshot(t *testing.T, s *Store, kind string) node.Snapshot {
	t.Helper()
	snap, n, err := s.Snapshot(context.Background(), kind)
	if err != nil {
		t.Fatal(err)
	}
	if n != seq(t, s) {
		t.Errorf("seq = %d, want %d", n, seq(t, s))
	}
	return snap
}

func TestSnapshot(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	addVersion(t, s, "gateway", "a: 1")
	if _, n, err := s.Snapshot(ctx, "gateway"); !errors.Is(err, ErrNotFound) || n != 1 {
		t.Fatalf("nothing active: seq %d, err %v; want 1, ErrNotFound", n, err)
	}
	activate(t, s, "gateway", 1, 0)
	addVersion(t, s, "ratelimitd", "r: 1")
	activate(t, s, "ratelimitd", 1, 0)
	if snap := snapshot(t, s, "gateway"); len(snap.Keys) != 0 || snap.Config != "a: 1" || snap.Version != 1 || snap.Kind != "gateway" {
		t.Errorf("no keys yet: %+v", snap)
	}

	sums := map[string]string{}
	changed := func(what string) {
		t.Helper()
		sum := snapshot(t, s, "gateway").Sum()
		if again := snapshot(t, s, "gateway").Sum(); again != sum {
			t.Errorf("%s: two reads differ", what)
		}
		if before, ok := sums[sum]; ok {
			t.Errorf("%s: same sum as %s", what, before)
		}
		sums[sum] = what
	}
	changed("start")
	addKey(t, s, "b")
	changed("key b")
	addKey(t, s, "a")
	changed("key a")
	if ks := snapshot(t, s, "gateway").Keys; len(ks) != 2 || ks[0].ID != "a" || ks[1].ID != "b" {
		t.Errorf("keys = %+v, want them by id, not by age", ks)
	}
	if err := s.RevokeKey(ctx, "alice", "b"); err != nil {
		t.Fatal(err)
	}
	changed("b revoked")
	before := snapshot(t, s, "gateway").Sum()
	addVersion(t, s, "gateway", "a: 2")
	if snapshot(t, s, "gateway").Sum() != before {
		t.Error("an upload changed the snapshot")
	}
	activate(t, s, "gateway", 2, 1)
	changed("version 2")

	addKey(t, s, "c")
	snap := snapshot(t, s, "gateway")
	if len(snap.Keys) != 2 || snap.Keys[0].ID != "a" || snap.Keys[1].ID != "c" || snap.Keys[0].Tenant != "acme" || len(snap.Keys[0].Hash) != 64 {
		t.Errorf("keys = %+v, want a and c", snap.Keys)
	}
	if r := snapshot(t, s, "ratelimitd"); r.Keys != nil || r.Config != "r: 1" {
		t.Errorf("ratelimitd = %+v, want its document and no keys", r)
	}
}

func TestSnapshotIsConsistent(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	addVersion(t, s, "gateway", "v: 1")
	addVersion(t, s, "gateway", "v: 2")
	activate(t, s, "gateway", 1, 0)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for from, to := int64(1), int64(2); ; from, to = to, from {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := s.Activate(ctx, "alice", "gateway", to, from); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range 200 {
		snap, n, err := s.Snapshot(ctx, "gateway")
		if err != nil {
			t.Error(err)
			break
		}
		// Uploads were seq 1 and 2, activating version 1 was 3: odd seq means version 1.
		if snap.Config != fmt.Sprintf("v: %d", snap.Version) || (n%2 == 1) != (snap.Version == 1) {
			t.Errorf("seq %d, version %d with body %q", n, snap.Version, snap.Config)
			break
		}
	}
	close(stop)
	wg.Wait()
}

func TestReportNode(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	addVersion(t, s, "gateway", "a: 1")
	activate(t, s, "gateway", 1, 0)
	seqBefore, audit := seq(t, s), len(actions(t, s))
	report := func(r node.Report) {
		t.Helper()
		if err := s.ReportNode(ctx, "node-key", r); err != nil {
			t.Fatal(err)
		}
	}
	report(node.Report{Kind: "gateway", Node: "gw-old"})
	exec(t, s, "UPDATE nodes SET last_seen = now() - interval '8 days'")
	report(node.Report{Kind: "gateway", Node: "gw-1", Error: "broken", RestartRequired: []string{"listen"}})
	report(node.Report{Kind: "ratelimitd", Node: "gw-1"})
	report(node.Report{Kind: "gateway", Node: "gw-1", Version: 1})

	ns, err := s.Nodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ns) != 2 {
		t.Fatalf("nodes = %+v, want gw-1 of each kind, and not gw-old", ns)
	}
	if n := ns[0]; n.Kind != "gateway" || n.Name != "gw-1" || n.Version != 1 || n.ActiveVersion != 1 || n.Error != "" ||
		n.RestartRequired == nil || len(n.RestartRequired) != 0 || n.KeyID != "node-key" || time.Since(n.LastSeen) > time.Minute {
		t.Errorf("gateway = %+v, want the second report", n)
	}
	if n := ns[1]; n.Kind != "ratelimitd" || n.ActiveVersion != 0 {
		t.Errorf("ratelimitd = %+v", n)
	}
	if seq(t, s) != seqBefore || len(actions(t, s)) != audit {
		t.Error("a report moved seq or was audited")
	}
}

const poll = "/v1/nodes/poll"

func pollBody(t *testing.T, r node.Report) string {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) (snap node.Snapshot) {
	t.Helper()
	if rec.Code != 200 {
		t.Fatalf("poll = %d: %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestPollSeesChanges(t *testing.T) {
	a := newAPI(t)
	want(t, a.do(adminKey, "POST", versions, gatewayDoc(1)), 201, "")
	want(t, a.do(adminKey, "POST", versions, gatewayDoc(2)), 201, "")
	activate(t, a.store, "gateway", 1, 0)

	begin := time.Now()
	snap := decode(t, a.do(nodeKey, "POST", poll, pollBody(t, node.Report{Kind: "gateway", Node: "gw"})))
	if took := time.Since(begin); took > time.Second {
		t.Errorf("the first poll took %v, want an immediate answer", took)
	}
	if snap.Version != 1 || snap.Config != gatewayDoc(1) || snap.ETag != snap.Sum() || snap.PepperCheck != node.PepperCheck(a.hasher) {
		t.Errorf("snapshot = %+v", snap)
	}

	for _, tc := range []struct {
		name string
		do   func()
	}{
		{"activate", func() { activate(t, a.store, "gateway", 2, 1) }},
		{"add key", func() { addKey(t, a.store, "app") }},
		{"revoke key", func() { want(t, a.do(adminKey, "POST", "/v1/keys/app/revoke", ""), 200, "") }},
	} {
		answer := make(chan *httptest.ResponseRecorder, 1)
		body := pollBody(t, node.Report{Kind: "gateway", Node: "gw", ETag: snap.ETag, Version: snap.Version})
		begin := time.Now()
		go func() { answer <- a.do(nodeKey, "POST", poll, body) }()
		waitReported(t, a.store, 1, begin)
		addVersion(t, a.store, "gateway", "unused: "+tc.name) // must not end the wait
		select {
		case rec := <-answer:
			t.Fatalf("%s: answered %d before anything changed", tc.name, rec.Code)
		case <-time.After(1500 * time.Millisecond):
		}
		tc.do()
		select {
		case rec := <-answer:
			next := decode(t, rec)
			if next.ETag == snap.ETag {
				t.Errorf("%s: same etag", tc.name)
			}
			snap = next
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: not seen within 3s", tc.name)
		}
	}
	if snap.Version != 2 || len(snap.Keys) != 0 {
		t.Errorf("last snapshot = %+v", snap)
	}
}

// waitReported returns once n nodes have polled since begin, and had time to
// reach the wait.
func waitReported(t *testing.T, s *Store, n int64, begin time.Time) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var got int64
		if err := s.pool.QueryRow(context.Background(), "SELECT count(*) FROM nodes WHERE last_seen >= $1", begin).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got >= n {
			time.Sleep(200 * time.Millisecond)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d polls arrived", got, n)
		}
	}
}

// Building a snapshot reads every key, so nodes must share it, and waiting
// must not repeat it.
func TestSnapshotIsShared(t *testing.T) {
	a := newAPI(t)
	addVersion(t, a.store, "gateway", "a: 1")
	activate(t, a.store, "gateway", 1, 0)
	a.pollEvery = 20 * time.Millisecond
	var builds atomic.Int64
	a.snapshot = func(ctx context.Context, kind string) (node.Snapshot, int64, error) {
		builds.Add(1)
		return a.store.Snapshot(ctx, kind)
	}
	etag := decode(t, a.do(nodeKey, "POST", poll, `{"kind":"gateway","node":"gw"}`)).ETag

	const n = 40
	begin := time.Now()
	codes := make(chan int, n)
	for i := range n {
		body := pollBody(t, node.Report{Kind: "gateway", Node: fmt.Sprint("n", i), ETag: etag})
		go func() { codes <- a.do(nodeKey, "POST", poll, body).Code }()
	}
	waitReported(t, a.store, n, begin)
	if got := builds.Load(); got != 1 {
		t.Errorf("%d builds while nothing changed, want 1", got)
	}
	addKey(t, a.store, "app")
	for range n {
		if c := <-codes; c != 200 {
			t.Errorf("poll = %d, want 200", c)
		}
	}
	if got := builds.Load(); got != 2 {
		t.Errorf("%d builds after one change, want 2", got)
	}
}

// A change right after the snapshot was read must not be missed.
func TestPollChangeDuringSnapshot(t *testing.T) {
	a := newAPI(t)
	addVersion(t, a.store, "gateway", "a: 1")
	activate(t, a.store, "gateway", 1, 0)
	a.pollWait, a.pollEvery = 3*time.Second, 20*time.Millisecond
	etag := decode(t, a.do(nodeKey, "POST", poll, `{"kind":"gateway","node":"gw"}`)).ETag
	addVersion(t, a.store, "gateway", "a: 2") // so the next poll builds again
	var once sync.Once
	a.snapshot = func(ctx context.Context, kind string) (node.Snapshot, int64, error) {
		snap, seq, err := a.store.Snapshot(ctx, kind)
		once.Do(func() { addKey(t, a.store, "app") })
		return snap, seq, err
	}
	if snap := decode(t, a.do(nodeKey, "POST", poll, pollBody(t, node.Report{Kind: "gateway", Node: "gw", ETag: etag}))); len(snap.Keys) != 1 {
		t.Errorf("keys = %v, want the one added during the read", snap.Keys)
	}
}

// Taking a node key away must also end what it is waiting for.
func TestPollKeyRemovedWhileWaiting(t *testing.T) {
	a := newAPI(t)
	addVersion(t, a.store, "gateway", "a: 1")
	activate(t, a.store, "gateway", 1, 0)
	etag := decode(t, a.do(nodeKey, "POST", poll, `{"kind":"gateway","node":"gw"}`)).ETag
	a.pollEvery = 20 * time.Millisecond
	var none atomic.Bool
	admins := a.admins
	a.admins = func() *keystore.Store {
		if none.Load() {
			return &keystore.Store{}
		}
		return admins()
	}
	begin := time.Now()
	answer := make(chan *httptest.ResponseRecorder, 1)
	body := pollBody(t, node.Report{Kind: "gateway", Node: "gw", ETag: etag})
	go func() { answer <- a.do(nodeKey, "POST", poll, body) }()
	waitReported(t, a.store, 1, begin)
	none.Store(true)
	addKey(t, a.store, "app")
	want(t, <-answer, 401, "unauthorized")
}

// With a silent Postgres, waiting nodes must fail together, not one by one.
func TestPollStoreSilent(t *testing.T) {
	a := newAPI(t)
	proxied, silent, hangUp := silentProxy(t, newURL(t), "")
	s, err := Open(context.Background(), proxied)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	t.Cleanup(hangUp)
	a.API.store, a.snapshot = s, s.Snapshot
	addVersion(t, s, "gateway", "a: 1")
	activate(t, s, "gateway", 1, 0)
	s.timeout, a.pollEvery = 500*time.Millisecond, 20*time.Millisecond
	etag := decode(t, a.do(nodeKey, "POST", poll, `{"kind":"gateway","node":"gw"}`)).ETag
	const n = 8
	begin := time.Now()
	codes := make(chan int, n)
	for i := range n {
		body := pollBody(t, node.Report{Kind: "gateway", Node: fmt.Sprint("n", i), ETag: etag})
		go func() { codes <- a.do(nodeKey, "POST", poll, body).Code }()
	}
	waitReported(t, s, n, begin)
	silent.Store(true)
	begin = time.Now()
	for range n {
		if c := <-codes; c != 503 {
			t.Errorf("poll = %d, want 503", c)
		}
	}
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("took %v", took)
	}
}

func TestPollWait(t *testing.T) {
	a := newAPI(t)
	if a.pollWait != 25*time.Second || a.pollEvery != time.Second {
		t.Errorf("waits %v, checks every %v", a.pollWait, a.pollEvery)
	}
	a.pollWait, a.pollEvery = 500*time.Millisecond, 50*time.Millisecond
	begin := time.Now()
	want(t, a.do(nodeKey, "POST", poll, `{"kind":"gateway","node":"gw"}`), 404, "no_active_config")
	if took := time.Since(begin); took < 400*time.Millisecond {
		t.Errorf("404 after %v, want it to wait", took)
	}
	addVersion(t, a.store, "gateway", "a: 1")
	activate(t, a.store, "gateway", 1, 0)
	snap := decode(t, a.do(nodeKey, "POST", poll, `{"kind":"gateway","node":"gw"}`))
	begin = time.Now()
	rec := a.do(nodeKey, "POST", poll, pollBody(t, node.Report{Kind: "gateway", Node: "gw", ETag: snap.ETag, Version: 1}))
	if took := time.Since(begin); rec.Code != 204 || rec.Body.Len() != 0 || took < 400*time.Millisecond {
		t.Errorf("unchanged: %d %q after %v, want 204 after the wait", rec.Code, rec.Body, took)
	}

	ns := want(t, a.do(viewerKey, "GET", "/v1/nodes", ""), 200, "")["nodes"].([]any)
	if len(ns) != 1 || ns[0].(map[string]any)["version"] != 1.0 || ns[0].(map[string]any)["key_id"] != "edge" {
		t.Errorf("fleet = %v", ns)
	}

	// B26: of these three polls, only the 404 and the 200 are logged.
	if n := strings.Count(a.logs.String(), poll); n != 2 || strings.Contains(a.logs.String(), snap.ETag) {
		t.Errorf("%d polls logged, want 2, without etags:\n%s", n, a.logs)
	}
}

func TestPollRejects(t *testing.T) {
	a := newAPI(t)
	a.pollWait = 50 * time.Millisecond
	for name, body := range map[string]string{
		"kind":             `{"kind":"envoy","node":"gw"}`,
		"no name":          `{"kind":"gateway","node":""}`,
		"name":             `{"kind":"gateway","node":"a/b"}`,
		"long name":        `{"kind":"gateway","node":"` + strings.Repeat("a", 254) + `"}`,
		"unknown field":    `{"kind":"gateway","node":"gw","x":1}`,
		"NUL":              `{"kind":"gateway","node":"gw","error":"\u0000"}`,
		"many settings":    `{"kind":"gateway","node":"gw","restart_required":["a"` + strings.Repeat(`,"a"`, 20) + `]}`,
		"long setting":     `{"kind":"gateway","node":"gw","restart_required":["` + strings.Repeat("a", 65) + `"]}`,
		"negative version": `{"kind":"gateway","node":"gw","version":-1}`,
	} {
		if rec := a.do(nodeKey, "POST", poll, body); rec.Code != 400 {
			t.Errorf("%s: %d, want 400: %s", name, rec.Code, rec.Body)
		}
	}
	if ns, err := a.store.Nodes(context.Background()); err != nil || len(ns) != 0 {
		t.Errorf("rejected reports were stored: %v, %v", ns, err)
	}
	want(t, a.do(nodeKey, "POST", poll, `{"kind":"gateway","node":"gw","error":"`+strings.Repeat("a", 16<<10)+`"}`), 413, "body_too_large")
	long := pollBody(t, node.Report{Kind: "gateway", Node: strings.Repeat("a", 253), Error: strings.Repeat("\"é", 500)})
	want(t, a.do(nodeKey, "POST", poll, long), 404, "no_active_config")
	if ns, err := a.store.Nodes(context.Background()); err != nil || len(ns) != 1 || len(ns[0].Error) > 1000 || len(ns[0].Error) < 990 {
		t.Errorf("a long error must be cut, not refused: %v, %v", ns, err)
	}
}

func TestPollStoreDown(t *testing.T) {
	a := newAPI(t)
	addVersion(t, a.store, "gateway", "a: 1")
	activate(t, a.store, "gateway", 1, 0)
	a.pollEvery = 50 * time.Millisecond
	snap := decode(t, a.do(nodeKey, "POST", poll, `{"kind":"gateway","node":"gw"}`))
	time.AfterFunc(300*time.Millisecond, a.store.Close)
	begin := time.Now()
	body := pollBody(t, node.Report{Kind: "gateway", Node: "gw", ETag: snap.ETag})
	want(t, a.do(nodeKey, "POST", poll, body), 503, "store_unavailable")
	if took := time.Since(begin); took > 6*time.Second {
		t.Errorf("took %v", took)
	}
	want(t, a.do(nodeKey, "POST", poll, body), 503, "store_unavailable")
}
