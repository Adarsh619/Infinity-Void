# Phase 5a: Token limits for AI traffic — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** a route can limit the tokens that an API key or tenant uses at Anthropic or OpenAI, streamed or not, with one shared provider key.

**Architecture:**
- The limiter learns to correct a charge afterwards: `Settle`, in both stores and in `Tiered`.
- A new package, `internal/ai`, knows the providers' formats: which endpoints exist, what a request may cost, and what `usage` says. It knows nothing about limits, HTTP routing or config.
- The gateway connects them on an AI route: read the body, reserve, proxy, read along, settle.

**Tech Stack:** Go 1.27.5 standard library and the existing packages. No new dependency: no provider SDK and no tokenizer.

**Spec:** [`docs/superpowers/specs/2026-12-24-phase5-ai-gateway-design.md`](../specs/2026-12-24-phase5-ai-gateway-design.md), section "5a: Token limits". Behaviours are cited as "B<n>", assumptions as "A<n>".

## Global Constraints

- **Owner rules:** ask before every commit, push and merge. One branch and one PR per task. Merge only when the PR is `CLEAN`.
- **TDD:** write the failing test first and watch it fail.
- **Ordinary routes don't change:** no new behaviour without an `ai` block. The existing tests keep their assertions; only fake limiters get the new `Settle` method.
- **Secrets:** the provider's key, prompts and answers never appear in a log, an error or a metric (B26). Errors name the variable, never its value.
- **No call to a real provider in tests or CI.** Tests use an `httptest` server that answers with recorded shapes from the providers' documentation.
- **Valkey permissions don't change:** scripts use only `GET`, `SET` and `TIME`, because users set up the least-privilege user from doc 06.
- **Values from the spec:** 4 bytes per token; 1,600 tokens per base64 item; `reserve_output` 4,096; `response_timeout` 10m; `max_body` 32 MiB; at most 4 MiB of an answer parsed; weights 1, 1, 0, 1.

## Review Focus

1. **The client hangs up in the middle of a stream.** The request costs its input plus at least the reserved output, and nothing leaks. Test: `TestAIClientLeaves` in Task 4.
2. **A request larger than the burst.** It passes on a full bucket, and the bucket then goes into debt. It isn't refused forever. Tests: `TestSettleDebt` in Task 1, `TestAIHugeRequest` in Task 4.
3. **OpenAI's cached tokens are counted twice,** because `prompt_tokens` includes them and Anthropic's `input_tokens` doesn't. Test: `TestUsage` in Task 2, with the same traffic in both formats giving the same `Usage`.
4. **An event is split across reads, or a line is very long.** The client still gets every byte unchanged. Tests: `TestReaderPassesBytesThrough` and `FuzzReader` in Task 2.
5. **An answer takes longer than 60 seconds.** Today's server deadline would cut it. Test: `TestAILongAnswer` in Task 4, with shortened deadlines.

---

### Task 1: Settle in the limiter

**Files:**
- Modify: `internal/limiter/limiter.go`, `gcra.go`, `tiered.go`, `local/local.go`, `valkey/valkey.go`
- Create: `internal/limiter/valkey/settle.lua`
- Test: the `_test.go` files next to them, and `valkey/integration_test.go`

**Interfaces:**
- Produces:
  ```go
  package limiter

  // Store is one stage: it can also correct an earlier charge.
  type Store interface {
      Limiter
      // Settle charges delta more, also beyond the burst, or refunds -delta.
      Settle(ctx context.Context, key string, p Policy, delta int64) error
  }

  // SettleTAT is the pure math behind Settle: the TAT to store.
  func SettleTAT(tat, now int64, p Policy, delta int64) int64

  type Tiered struct { // Local and Global were Limiter
      Local, Global Store
      OnStoreError  func(error)
  }

  // Settle replaces the reservation that Allow admitted with decision d by the actual cost.
  func (t *Tiered) Settle(ctx context.Context, key string, p Policy, reserved, actual int64, d Decision) error
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestSettleTAT`, a table with T = 1ms and burst 10: a charge from an empty key; a charge beyond the burst; a refund; a refund larger than the debt gives `now`, never less (B16); a delta near `math.MaxInt64` doesn't overflow, and stays under `maxSpanMicros`.
  - `TestSettleDebt` for `local` and `valkey` (miniredis): burst 10, `Allow` 10, `Settle` +20. The next `Allow` is denied with `RetryAfter` of 21 T, and allowed again after that time (B15).
  - `TestSettleRefund`: after `Allow` 10 and `Settle` −7, exactly 7 more pass.
  - `TestSettleUnknownKey`: a refund for a key that no longer exists creates nothing.
  - `TestValkeySettleMatchesGo`: 1,000 random sequences of `Allow` and `Settle` give the same results in Go and Lua, as `TestValkeyMatchesGo` does for `Allow`.
  - `TestTieredDeniedReservation`: a global denial at cost 5 leaves the local bucket unchanged; at cost 1 it stays charged (B11).
  - `TestTieredSettle`: with a known decision, both stages get `actual − reserved`. With `Remaining: -1`, the global stage gets `actual` (B19). An error of the global stage reaches `OnStoreError` and the caller; the local stage is settled anyway.
  - Integration: `TestValkeyLeastPrivilege` also settles, with the user from doc 06.
- [ ] **Step 2:** Run `go test ./internal/limiter/...`. Expected: FAIL (`Settle` undefined).
- [ ] **Step 3: Implement.** `settle.lua` takes the key, T and the delta. It ends a refunded bucket with `SET key now PX 1`, not `DEL`. `valkey.Store.Settle` goes through `run`, so it is bounded and finishes in the background like `Allow`.
- [ ] **Step 4:** Run the tests, also with `-tags=integration` and `-race` in Docker. Expected: PASS.
- [ ] **Step 5:** Ask, then commit: `feat(limiter): settle a charge after the fact`

### Task 2: The providers' formats

**Files:**
- Create: `internal/ai/request.go`, `internal/ai/usage.go`, `internal/ai/reader.go`, their `_test.go` files, `internal/ai/fuzz_test.go`, `internal/ai/testdata/*`
- Modify: `.github/workflows/ci.yml` (fuzz matrix)

**Interfaces:**
- Produces:
  ```go
  package ai

  type Format string // Anthropic = "anthropic", OpenAI = "openai"

  type Endpoint int // NotAllowed (0), Unmetered, Metered
  func Classify(f Format, method, path string) Endpoint // path without the route's prefix

  type Request struct {
      Stream         bool
      EstimatedInput int64  // tokens
      MaxOutput      int64  // the request's own limit, times n; 0 = none given
      Body           []byte // what to send: the original bytes unless usage had to be asked for
      HideUsage      bool   // remove the usage chunk again (B22)
  }
  var ErrNotObject, ErrBackground error
  func ParseRequest(f Format, path string, body []byte) (Request, error)

  type Usage struct{ Input, Output, CacheRead, CacheWrite int64 }
  type Weights struct{ Input, Output, CacheRead, CacheWrite int64 }
  func (u Usage) Cost(w Weights) int64 // saturates instead of overflowing

  // Reader passes an answer through and reads its usage on the way.
  type Reader struct{ /* ... */ }
  func NewReader(f Format, path, contentType string, body io.ReadCloser, hideUsage bool) *Reader
  func (r *Reader) Read(p []byte) (int, error)
  func (r *Reader) Close() error
  // Result is valid after the last Read. final is false if the answer ended
  // without the provider's last word; u then has what was known (B17).
  func (r *Reader) Result() (u Usage, final bool)
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestClassify`: every row of B3, plus a trailing slash, `GET /v1/messages`, `/v1/messages/batches`, `/v1/files`, `/v1/responses/{id}` and an empty path, all `NotAllowed`.
  - `TestParseRequest`: the output limits of B8 for the three endpoints, with `n: 3` tripling it; a missing limit gives 0; a text of 4,000 bytes gives about 1,000 tokens; a body with one 2 MB image gives under 2,000; an array, a number and broken JSON give `ErrNotObject`; `background: true` gives `ErrBackground`.
  - `TestParseRequestKeepsBody`: the body is byte-identical unless it is a streamed Chat Completion. There, `include_usage` is set, every other field keeps its exact value (large integers and unknown fields included), and `HideUsage` is true only if the client hadn't asked for usage.
  - `TestUsage`: the same traffic (100 input, 900 cache reads, 50 cache writes, 200 output) as recorded JSON in all three APIs gives the same `Usage` (B14).
  - `TestReaderStream`: recorded streams of all three APIs. Anthropic: input from `message_start`, cumulative output from the last `message_delta`, unknown event types ignored. OpenAI: the usage chunk; `response.completed` and `response.incomplete`.
  - `TestReaderUnfinished`: each stream cut after half of its bytes gives `final == false`. For Anthropic the input side is known. `Output` is the larger of the reported number and the text bytes seen, divided by 4.
  - `TestReaderPassesBytesThrough`: with reads of 1 byte, 7 bytes and 64 KiB, the output equals the input. With `hideUsage`, exactly the usage chunk is missing.
  - `TestReaderBounds`: a line of 5 MiB and a JSON answer of 5 MiB pass through unchanged, with `final == false`, and the reader holds at most 4 MiB.
  - `FuzzReader`: arbitrary bytes and split points never panic and never change the bytes; `FuzzParseRequest`: never panics, and `Body` is valid JSON if the input was.
- [ ] **Step 2:** Run `go test ./internal/ai/`. Expected: FAIL (no package).
- [ ] **Step 3: Implement.** Decode the top level into `map[string]json.RawMessage`, so that unknown fields survive. For the estimate, walk the tokens of `json.Decoder` and add up the strings. A string counts as a base64 item if it starts with `data:`, or if its field is `data` or `file_data` and it is longer than 1 KiB.
- [ ] **Step 4:** Run the tests and both fuzz targets for 20 seconds each, in Docker. Expected: PASS. Add them to the matrix in `ci.yml`.
- [ ] **Step 5:** Ask, then commit: `feat(ai): read requests and usage of Anthropic and OpenAI`

### Task 3: Configuration and provider keys

**Files:**
- Modify: `internal/config/config.go`, `config_test.go`, `fuzz_test.go`
- Create: `internal/ai/keys.go`, `internal/ai/keys_test.go`

**Interfaces:**
- Consumes: `ai.Format`, `ai.Weights`.
- Produces:
  ```go
  package config

  type Route struct { // new field
      AI *AI // nil = an ordinary route
  }
  type AI struct {
      Format          ai.Format
      ProviderKey     string // lower-case name, [a-z0-9_]{1,32}
      Tokens          limiter.Policy
      ReserveOutput   int64
      Weights         ai.Weights
      ResponseTimeout time.Duration
      MaxBody         int64
  }

  package ai
  // ProviderKey reads IV_PROVIDER_KEY_<NAME>. Errors name the variable, not its value.
  func ProviderKey(name string) (string, error)
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestAIConfig`: the example from the spec gives exactly these values; with only the required fields, the defaults apply.
  - `TestAIConfigRejects`, each error naming the field: `key: ip` and `key: header:X`; an unknown format; a missing `provider_key`, or one with a character outside the pattern; `tokens` with the name of another policy or the prefix `rls.`; a negative weight, or all weights 0; `reserve_output` below 1; `response_timeout` of 0 or over 1h; `max_body` of 0 or over 64 MiB; an unknown field in `ai`; an `http://` upstream that isn't loopback, without `allow_plaintext` (B6).
  - `TestMaxBodyUnits`: `32MiB`, `512KiB` and a plain number of bytes are accepted; `32MB`, `-1` and `1.5MiB` are not.
  - `TestProviderKey`: set; missing; empty; with a trailing newline, which is refused and not trimmed, like the pepper.
  - The example from the spec becomes a seed of `FuzzConfigLoad`.
- [ ] **Step 2:** Run `go test ./internal/config/ ./internal/ai/`. Expected: FAIL.
- [ ] **Step 3: Implement.** `config` doesn't read the environment: `ivcontrol` validates documents with the same loader and doesn't have the provider's key. The gateway reads it when it builds the handler, so a missing key refuses the reload there and shows up in the fleet view.
- [ ] **Step 4:** Run the tests. Expected: PASS.
- [ ] **Step 5:** Ask, then commit: `feat(config): AI routes`

### Task 4: The AI route in the gateway

**Files:**
- Create: `internal/gateway/ai.go`, `internal/gateway/ai_test.go`
- Modify: `internal/gateway/gateway.go`, `internal/obs/obs.go`, `internal/obs/obs_test.go`

**Interfaces:**
- Consumes: everything from Tasks 1 to 3.
- Produces:
  ```go
  package gateway
  // Settler is what an AI route needs besides limiter.Limiter; *limiter.Tiered has it.
  type Settler interface {
      Settle(ctx context.Context, key string, p limiter.Policy, reserved, actual int64, d limiter.Decision) error
  }

  package obs
  func (m *Metrics) AITokens(ctx context.Context, route, kind string, n int64)
  func (m *Metrics) AISettlement(ctx context.Context, route, result string)
  ```
  `gateway.New` returns an error if the config has an AI route and the limiter isn't a `Settler`, or if a provider key is missing.

- [ ] **Step 1: Write the failing tests,** against an `httptest` provider that records what it got:
  - `TestAIRequest` (B2, B5, B13, B23, B25): the prefix is gone; the provider gets its own key and neither the caller's `X-API-Key` nor `Authorization`; it is asked for `Accept-Encoding: identity`; the bucket is charged with the actual cost and not the estimate; the answer arrives unchanged, but without the provider's account headers and with its `Retry-After`.
  - `TestAIMissingKey` (B6): without `IV_PROVIDER_KEY_ANTHROPIC`, `gateway.New` fails and names the variable. A reload with such a config keeps the old one.
  - `TestAISettleFails` (B20): if settling fails, the client's answer is complete and not delayed by more than `store_timeout`; the reservation stays, and `iv_ai_settlements_total{result="failed"}` counts it.
  - `TestAIAuth`: `X-API-Key` works, `Authorization: Bearer` works, both at once give 400, neither gives 401. On an ordinary route, `Authorization` still passes through and doesn't log anyone in.
  - `TestAIEndpoints`: a request to `/v1/messages/batches` is a 403 that charges nothing; `count_tokens` passes and charges only the request limit.
  - `TestAIStream`: each event reaches the client before the provider sends the next one, for all three APIs. A Chat Completions client that didn't ask for usage gets no chunk with empty `choices`.
  - `TestAIDenied`: the third request over the token limit is a 429 with `Retry-After` and the headers of the token policy; the provider never sees it; it costs no tokens.
  - `TestAIHugeRequest`: an estimate above the burst passes on a full bucket (B9), and the next request waits for the debt.
  - `TestAIClientLeaves`: the client closes a stream after two events. The provider's request is cancelled, and the charge is the known input plus `reserve_output` (B17).
  - `TestAIProviderError`: a 429, a 529 and a broken connection each refund the reservation completely (B18). The error body reaches the client and isn't logged.
  - `TestAIStoreDown`: with a failing global store, the request passes (`fail_open`), and the full cost is settled (B19). With `fail_open: false` it is a 429.
  - `TestAILongAnswer`: with the server's `WriteTimeout` and the header timeout set to 100ms, an answer that starts after 200ms and streams for 400ms arrives completely. After `response_timeout` it is cut.
  - `TestAIBody`: over `max_body` gives 413; on an ordinary route the limit is still 10 MiB; a broken body gives 400 and charges no tokens.
  - `TestAIPrivacy`: with a prompt, an answer and a provider key that contain marker words, none of them appears in the access log, the error log or the metrics.
  - `TestAIShadow`, `TestAIMetrics` and the new log fields (B12, B27, B28).
- [ ] **Step 2:** Run `go test ./internal/gateway/ ./internal/obs/`. Expected: FAIL.
- [ ] **Step 3: Implement.** Keep `serve` readable: AI routes branch off after the request limit into `serveAI` in `ai.go`. Extend the deadlines per request with `http.ResponseController`, not on the server, so that ordinary routes keep theirs. Give AI routes their own transport, with `response_timeout` as its header timeout.
- [ ] **Step 4:** Run the tests with `-race` in Docker. Expected: PASS. Then measure an ordinary route with the bench stack before and after. Expected: no difference beyond the noise in doc 05.
- [ ] **Step 5:** Ask, then commit: `feat(gateway): limit AI traffic by tokens`

### Task 5: Shutdown and the chart

**Files:**
- Modify: `cmd/gateway/main.go` and its tests, `deploy/helm/infinity-void/` (`values.yaml`, `values.schema.json`, `templates/_helpers.tpl`, `README.md`), `test/chart/`

**Interfaces:**
- Produces: `-drain-timeout` (default `10s`), and the chart values `gateway.drainSeconds` (default 10) and `gateway.providerKeys`:
  ```yaml
  gateway:
    drainSeconds: 300
    providerKeys:
      - {name: anthropic, secret: iv-anthropic, key: API_KEY} # becomes IV_PROVIDER_KEY_ANTHROPIC
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestRunDrainTimeout`: with 2s, an answer that needs 1s more after the stop signal is finished; one that needs 5s is cut after 2s, and the program still exits with 0. A value of 0 or below is refused at startup.
  - Chart: `TestSecretsPerProgram` has a row for provider keys, and only the gateway gets them. `terminationGracePeriodSeconds` is `drainSeconds` + 20 for the gateway and stays 30 for the others. A name outside `[a-z0-9_]{1,32}`, a duplicate name and a missing `secret` are refused, with the setting's name in the error.
- [ ] **Step 2:** Run them. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** Run the tests and the `kind` suite. Expected: PASS.
- [ ] **Step 5:** Ask, then commit: `feat: let long answers finish on shutdown, provider keys in the chart`

### Task 6: End to end and documentation

**Files:**
- Create: `docs/09-ai-gateway.md`, `test/e2e/ai_test.go` (tag `e2e`), `test/fakeprovider/main.go`
- Modify: `deploy/compose/docker-compose.yml`, `deploy/compose/gateway.yaml`, `README.md`, `docs/README.md`, docs 02 to 07, `CLAUDE.md`, the spec's status

- [ ] **Step 1: Write the failing e2e tests** against a fake provider in the Compose stack: a streamed and a normal answer in each format; two gateways share one token limit; after a burst of long answers the next request gets 429, and passes again after `Retry-After`.
- [ ] **Step 2:** Run them. Expected: FAIL (no such route).
- [ ] **Step 3: Build the fake provider,** a small Go program that answers all three APIs with a configurable number of tokens and delay. It is only in the Compose stack, never in the released image.
- [ ] **Step 4:** Run both e2e suites. Expected: PASS.
- [ ] **Step 5: Write the guide:** setting up a provider key, Anthropic's and OpenAI's SDKs with a changed base URL, choosing `tokens` and `reserve_output`, what counts, what an interrupted answer costs, what isn't supported and why, what happens while Valkey is down, and that gateways must be upgraded before such a config is activated (B31). Every command is run before it is written down.
- [ ] **Step 6: Try it with a real provider,** only with the owner: it needs their key and costs a few cents. The owner sets the key in their own terminal. Compare the gateway's token counts with the provider's usage page.
- [ ] **Step 7:** Ask, then commit: `docs: AI gateway guide, e2e tests`

---

## Deferred, not in this plan

- Dollar budgets, prices and usage per tenant: 5b.
- MCP, and checking without counting in `ratelimitd`: 5c.
- Calendar quotas for ordinary routes, sliding window, concurrency limiter: 5d.
- Errors in the provider's own JSON shape. The SDKs decide by the status code and `Retry-After`, which are right.
- Limits per model. It needs a list of known models, which comes with the prices in 5b.
