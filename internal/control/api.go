package control

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/node"
	"github.com/Adarsh619/infinity-void/internal/obs"
	"github.com/Adarsh619/infinity-void/internal/rls"
)

// Roles. An admin key's tenant is its role.
const (
	public   = "" // no key needed: health checks only
	viewer   = "viewer"
	nodeRole = "node"  // polling only
	admin    = "admin" // everything
)

const (
	// maxDocument fits hundreds of routes. yaml.v3 checks for duplicate keys in
	// quadratic time: about 1s at this size, minutes at 1 MiB.
	maxDocument = 128 << 10
	maxJSON     = 4 << 10
	maxPoll     = 16 << 10 // a node's error of maxDetail bytes, escaped
	maxComment  = 200      // characters
	// A node lists the settings that need a restart; there are only a few.
	maxSettings, maxSettingLen = 20, 64
	maxKeyLen                  = 256
	maxLimit                   = 200
	maxDetail                  = 1000 // bytes; YAML reports every bad line
	clientGone                 = 499  // nginx's code for a client that hung up; nobody receives it
)

// kinds maps each config kind to the check its documents must pass: the same
// code the process that will load them runs.
var kinds = map[string]func([]byte) error{
	"gateway": func(raw []byte) error {
		c, err := config.Parse(raw)
		if err == nil && c.KeysFile != "" && c.KeysFile != "keys.yaml" {
			err = errors.New("api_keys_file must be keys.yaml: the control plane delivers that file")
		}
		return err
	},
	"ratelimitd": func(raw []byte) error {
		_, err := rls.Parse(raw)
		return err
	},
}

// route is one endpoint. Handlers get the admin key's id as actor.
type route struct {
	pattern, role string
	handle        func(w http.ResponseWriter, r *http.Request, actor string)
}

// API is the admin HTTP API.
type API struct {
	store  *Store
	admins func() *keystore.Store
	h      *keyhash.Hasher
	m      *obs.Metrics
	log    *slog.Logger
	routes []route
	mux    *http.ServeMux

	pollWait, pollEvery time.Duration                                                        // how long a poll waits, and how often it looks
	snapshot            func(ctx context.Context, kind string) (node.Snapshot, int64, error) // store.Snapshot; tests replace it
	latest              map[string]*latest                                                   // by kind
	stopping            chan struct{}
	stopOnce            sync.Once
}

// NewAPI serves s. admins returns the current admin keys, read once per
// request; m may be nil.
func NewAPI(s *Store, admins func() *keystore.Store, h *keyhash.Hasher, m *obs.Metrics, log *slog.Logger) *API {
	a := &API{store: s, admins: admins, h: h, m: m, log: log, mux: http.NewServeMux(),
		pollWait: 25 * time.Second, pollEvery: time.Second, snapshot: s.Snapshot, stopping: make(chan struct{}), latest: map[string]*latest{}}
	for kind := range kinds {
		a.latest[kind] = &latest{lock: make(chan struct{}, 1)}
	}
	a.routes = []route{
		{"GET /healthz", public, func(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = w.Write([]byte("ok")) }},
		{"GET /readyz", public, a.ready},
		{"POST /v1/configs/{kind}/versions", admin, a.createVersion},
		{"GET /v1/configs/{kind}/versions", viewer, a.listVersions},
		{"GET /v1/configs/{kind}/versions/{version}", viewer, a.getVersion},
		{"POST /v1/configs/{kind}/activate", admin, a.activate},
		{"POST /v1/keys", admin, a.createKey},
		{"GET /v1/keys", viewer, a.listKeys},
		{"POST /v1/keys/{id}/revoke", admin, a.revokeKey},
		{"GET /v1/audit", viewer, a.audit},
		{"POST /v1/nodes/poll", nodeRole, a.poll},
		{"GET /v1/nodes", viewer, a.listNodes},
		// Also catches a known path with another method.
		{"/", public, func(w http.ResponseWriter, _ *http.Request, _ string) {
			writeError(w, 404, "not_found", "no such endpoint")
		}},
	}
	for _, rt := range a.routes {
		a.mux.HandleFunc(rt.pattern, func(w http.ResponseWriter, r *http.Request) { a.serve(w.(*recorder), r, rt) })
	}
	return a
}

// recorder collects what the request log and metric need.
type recorder struct {
	http.ResponseWriter
	status       int
	route, actor string
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	rec := &recorder{ResponseWriter: w, route: "none"}
	defer func() { // also on a panic, which goes on to net/http
		if rec.status == 0 {
			rec.status = http.StatusInternalServerError
		}
		a.m.ControlRequest(r.Context(), rec.route, rec.status)
		if (r.URL.Path == "/healthz" || r.URL.Path == "/readyz") && rec.status == http.StatusOK {
			return // probes come every few seconds
		}
		if rec.status == http.StatusNoContent {
			return // a poll without news: two a minute for every node
		}
		logged := r.URL.Path
		if strings.Contains(rec.route, "{id}") { // someone may paste a key instead of its id; the audit log has real ids
			_, logged, _ = strings.Cut(rec.route, " ")
		}
		a.log.Info("request", "method", r.Method, "path", logged, "status", rec.status,
			"duration_ms", float64(time.Since(start).Microseconds())/1000, "actor", rec.actor)
	}()
	if r.URL.Path != path.Clean(r.URL.Path) { // the mux would redirect, in HTML
		writeError(rec, 404, "not_found", "no such endpoint")
		return
	}
	a.mux.ServeHTTP(rec, r)
}

// serve authenticates and authorises before the handler can read the body.
func (a *API) serve(w *recorder, r *http.Request, rt route) {
	if rt.pattern != "/" {
		w.route = rt.pattern // never the path: clients choose that
	}
	if rt.role != public {
		id, ok := a.authenticate(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.Header().Set("Connection", "close") // or the server first waits for a body nobody reads
			writeError(w, 401, "unauthorized", "send Authorization: Bearer <admin key>")
			return
		}
		w.actor = id.ID
		if id.Tenant != admin && id.Tenant != rt.role {
			w.Header().Set("Connection", "close")
			writeError(w, 403, "forbidden", "this key's role may not do that")
			return
		}
	}
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil { // r.URL.Query() would drop the bad part
		writeError(w, 400, "bad_request", "malformed query string")
		return
	}
	rt.handle(w, r, w.actor)
}

func (a *API) authenticate(r *http.Request) (keystore.Key, bool) {
	h := r.Header.Values("Authorization")
	if len(h) != 1 {
		return keystore.Key{}, false
	}
	scheme, key, _ := strings.Cut(h[0], " ")
	if !strings.EqualFold(scheme, "Bearer") || key == "" || len(key) > maxKeyLen {
		return keystore.Key{}, false
	}
	return a.admins().Lookup(a.h.Sum(key))
}

func (a *API) ready(w http.ResponseWriter, r *http.Request, _ string) {
	if err := a.store.Ping(r.Context()); err != nil {
		a.storeError(w, r, err)
		return
	}
	_, _ = w.Write([]byte("ok"))
}

func (a *API) createVersion(w http.ResponseWriter, r *http.Request, actor string) {
	check, ok := kinds[r.PathValue("kind")]
	if !ok {
		writeError(w, 404, "not_found", "no such config kind")
		return
	}
	comment := r.URL.Query().Get("comment")
	if !utf8.ValidString(comment) || utf8.RuneCountInString(comment) > maxComment {
		writeError(w, 400, "bad_request", fmt.Sprintf("comment must be valid UTF-8 of at most %d characters", maxComment))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDocument))
	if err != nil {
		bodyError(w, err)
		return
	}
	if err := check(raw); err != nil {
		writeError(w, 400, "invalid_config", err.Error())
		return
	}
	v, created, err := a.store.CreateVersion(r.Context(), actor, r.PathValue("kind"), string(raw), comment)
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, v)
}

func (a *API) listVersions(w http.ResponseWriter, r *http.Request, _ string) {
	if _, ok := kinds[r.PathValue("kind")]; !ok {
		writeError(w, 404, "not_found", "no such config kind")
		return
	}
	before, limit, ok := page(w, r.URL.Query())
	if !ok {
		return
	}
	vs, err := a.store.Versions(r.Context(), r.PathValue("kind"), before, limit)
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"versions": vs})
}

func (a *API) getVersion(w http.ResponseWriter, r *http.Request, _ string) {
	n, err := strconv.ParseInt(r.PathValue("version"), 10, 64)
	if err != nil {
		writeError(w, 404, "not_found", "no such version")
		return
	}
	body, err := a.store.Body(r.Context(), r.PathValue("kind"), n)
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = io.WriteString(w, body)
}

func (a *API) activate(w http.ResponseWriter, r *http.Request, actor string) {
	if _, ok := kinds[r.PathValue("kind")]; !ok {
		writeError(w, 404, "not_found", "no such config kind")
		return
	}
	var req struct {
		Version  int64 `json:"version"`
		Expected int64 `json:"expected"` // the version the caller believes is active; 0 = none
	}
	if !readJSON(w, r, maxJSON, &req) {
		return
	}
	active, err := a.store.Activate(r.Context(), actor, r.PathValue("kind"), req.Version, req.Expected)
	if errors.Is(err, ErrConflict) {
		writeJSON(w, 409, map[string]any{
			"error": "conflict", "detail": "expected is not the active version; check what changed, then try again", "active": active,
		})
		return
	}
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"active": active})
}

// createKey makes a key, or imports one by its hash. A new key is in the answer
// and nowhere else: it can't be shown again.
func (a *API) createKey(w http.ResponseWriter, r *http.Request, actor string) {
	var req struct {
		ID     string          `json:"id"`
		Tenant string          `json:"tenant"`
		Hash   json.RawMessage `json:"hash"` // raw, to tell "absent" from null: a broken import must not make a new key
	}
	if !readJSON(w, r, maxJSON, &req) {
		return
	}
	if !keystore.ValidName(req.ID) || !keystore.ValidName(req.Tenant) {
		writeError(w, 400, "bad_request", "id and tenant must be 1 to 64 letters, digits, _ or -")
		return
	}
	var key, hash string
	if req.Hash == nil {
		key = rand.Text() // 128 bits
		hash = a.h.Sum(key)
	} else if err := json.Unmarshal(req.Hash, &hash); err != nil || !keystore.ValidHash(hash) {
		// Not quoted: it may be the key itself, pasted by mistake.
		writeError(w, 400, "bad_request", "hash must be the 64 lowercase hex characters that ivkey prints")
		return
	} else if _, isAdmin := a.admins().Lookup(hash); isAdmin {
		writeError(w, 400, "bad_request", "that is an admin key; it must not work on the gateways as well")
		return
	}
	k, err := a.store.AddKey(r.Context(), actor, req.ID, req.Tenant, hash)
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	writeJSON(w, 201, struct {
		Key
		Plain string `json:"key,omitempty"`
	}{k, key})
}

func (a *API) listKeys(w http.ResponseWriter, r *http.Request, _ string) {
	q := r.URL.Query()
	if q.Has("before") {
		writeError(w, 400, "bad_request", "keys are listed by id: use after=<last id>, not before")
		return
	}
	_, limit, ok := page(w, q)
	if !ok {
		return
	}
	ks, err := a.store.Keys(r.Context(), q.Get("after"), limit)
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"keys": ks})
}

func (a *API) revokeKey(w http.ResponseWriter, r *http.Request, actor string) {
	id := r.PathValue("id")
	if err := a.store.RevokeKey(r.Context(), actor, id); err != nil {
		a.storeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "revoked": true})
}

func (a *API) audit(w http.ResponseWriter, r *http.Request, _ string) {
	before, limit, ok := page(w, r.URL.Query())
	if !ok {
		return
	}
	es, err := a.store.Audit(r.Context(), before, limit)
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"entries": es})
}

// page reads before (default 0, the newest) and limit. If one is invalid it
// answers the request and returns false.
func page(w http.ResponseWriter, q url.Values) (before int64, limit int, ok bool) {
	limit = 50
	var err1, err2 error
	if s := q.Get("before"); s != "" {
		before, err1 = strconv.ParseInt(s, 10, 64)
	}
	if s := q.Get("limit"); s != "" {
		limit, err2 = strconv.Atoi(s)
	}
	if err1 != nil || err2 != nil || before < 0 || limit < 1 || limit > maxLimit {
		writeError(w, 400, "bad_request", fmt.Sprintf("limit must be 1 to %d, and before a number from an earlier page", maxLimit))
		return 0, 0, false
	}
	return before, limit, true
}

// readJSON decodes a JSON object of at most limit bytes into v. If that fails it answers the
// request and returns false.
func readJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if err = dec.Decode(new(any)); errors.Is(err, io.EOF) {
			return true
		}
		if err == nil {
			err = errors.New("one JSON object expected")
		}
	}
	bodyError(w, err)
	return false
}

func bodyError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		w.Header().Set("Connection", "close")
		writeError(w, 413, "body_too_large", fmt.Sprintf("at most %d bytes", tooLarge.Limit))
		return
	}
	var wrongType *json.UnmarshalTypeError
	if errors.As(err, &wrongType) { // its text names Go types
		writeError(w, 400, "bad_request", "expected a JSON object; check the type of "+cmp.Or(wrongType.Field, "the body"))
		return
	}
	writeError(w, 400, "bad_request", err.Error())
}

func (a *API) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case r.Context().Err() != nil:
		writeError(w, clientGone, "canceled", "the client hung up")
	case errors.Is(err, ErrNotFound):
		writeError(w, 404, "not_found", "no such object")
	case errors.Is(err, ErrExists):
		writeError(w, 409, "exists", "the id or the key is already in use")
	case errors.Is(err, ErrInvalid):
		writeError(w, 400, "bad_request", err.Error())
	default:
		a.log.Error("store failed", "err", err)
		writeError(w, 503, "store_unavailable", "the database did not answer; check the audit log before repeating a change")
	}
}

func writeError(w http.ResponseWriter, status int, code, detail string) {
	if len(detail) > maxDetail {
		detail = strings.ToValidUTF8(detail[:maxDetail], "") + " ..."
	}
	writeJSON(w, status, map[string]string{"error": code, "detail": detail})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
