# Phase 5 design: AI gateway

> Status: **Approved** (24 Dec 2026). It extends [02 · Architecture](../../02-architecture.md) §4 and §8 and [03 · Algorithms](../../03-algorithms.md), "Weighted cost and LLM tokens".
> Roadmap row: "AI gateway: token cost reserve and settle, per-tenant dollar budgets, streaming settle, MCP route with per-tool limits".

## Why

An AI request can cost a hundred times as much as the one before it, and nobody knows the price until the answer has ended. A limit on the number of requests doesn't protect a budget. Phase 5 limits what AI traffic really uses: tokens, money and tool calls.

## Split

| Part | Delivers | You can use it when done |
|---|---|---|
| **5a** ([plan](../plans/2026-12-24-phase5a-token-limits.md)) | Token limits per API key or tenant, for the APIs of Anthropic and OpenAI, streamed or not | A team shares one provider key without one member using up the rate limit |
| **5b** | Prices, and budgets in dollars per calendar day or month | A tenant can't spend more than its budget |
| **5c** | MCP routes with limits per tool; `ratelimitd` can check without counting | An agent can't call an expensive tool without end |

5b and 5c get their own detailed section and plan when 5a is done. This document fixes only their main decisions, so that 5a doesn't get in their way.

## Not in Phase 5

- Translating between providers, routing by model, failover, caching of answers, prompt filters.
- Tokenizers. The gateway estimates before the answer and uses the provider's own numbers after it.
- Amazon Bedrock and Google Vertex AI: other paths, other logins and, on Bedrock, another stream format.
- The provider's asynchronous APIs (batches, background answers). Their usage isn't in the answer, so they can't be limited this way.
- Calendar quotas for ordinary routes, the sliding window and the concurrency limiter. They were "5b" in the old roadmap and become **5d**.

## Facts this design rests on

Checked on 24 Dec 2026.

| Fact | Source |
|---|---|
| Anthropic: `usage` has `input_tokens`, `cache_creation_input_tokens`, `cache_read_input_tokens` and `output_tokens`. `input_tokens` **excludes** cached tokens | [Rate limits](https://platform.claude.com/docs/en/api/rate-limits) |
| Anthropic: with compaction, the advisor tool or server-side fallback, the top level of `usage` **leaves out** billed tokens. The sum over `usage.iterations` has them all | [Compaction](https://platform.claude.com/docs/en/build-with-claude/compaction-threshold), [advisor](https://platform.claude.com/docs/en/agents-and-tools/tool-use/advisor-tool), [fallback](https://platform.claude.com/docs/en/build-with-claude/refusals-and-fallback/server-side-fallback/pricing) |
| Anthropic streams: `message_start` has the input side; `message_delta` has **cumulative** numbers, possibly with the input side again. New event types may appear | [Streaming](https://platform.claude.com/docs/en/build-with-claude/streaming) |
| OpenAI Chat Completions: `prompt_tokens` **includes** `prompt_tokens_details.cached_tokens`. A stream has usage only with `stream_options.include_usage`, in one extra chunk whose `choices` is empty. It is missing if the stream is interrupted | [API reference](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create) |
| OpenAI Responses: `usage` has `input_tokens`, `input_tokens_details.cached_tokens` and `.cache_write_tokens`, and `output_tokens`. A stream has it in `response.completed`, `response.incomplete` or `response.failed` | [`openai-go`](https://github.com/openai/openai-go/blob/main/responses/response.go) |
| Anthropic doesn't count cache reads towards input limits, and ignores `max_tokens` for output limits | [Rate limits](https://platform.claude.com/docs/en/api/rate-limits) |
| Cache writes, cache reads, fast mode, US-only inference, prompt length and web searches all change the price | [Pricing](https://platform.claude.com/docs/en/about-claude/pricing) |
| MCP 2026-07-28 mirrors the method and the tool name into the headers `Mcp-Method` and `Mcp-Name`, and servers must refuse a mismatch with the body. A gateway that enforces policy on them should refuse older protocol versions | [Streamable HTTP](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http) |

## Assumptions (accepted at review)

1. **Anthropic and OpenAI first.** Many other providers and local servers offer an OpenAI-compatible API, so the `openai` format reaches them too, if they report usage the same way.
2. **The gateway holds the provider's key; callers use gateway keys.** That is what makes a limit per team possible. Keys that callers bring themselves are not supported.
3. **Soft by one request.** The gateway reserves an estimate and corrects it afterwards. One answer can take a key below zero; the next request then waits. Every AI gateway in the research works like this. The alternative, always reserving `max_tokens`, blocks most teams: SDK users routinely send 64,000 and use 2,000.
4. **The reservation for the answer is at most 4,096 tokens** unless configured otherwise, for the reason in A3.
5. **Cache reads don't count by default,** as at Anthropic. Weights can change that.
6. **Token limits fail open by default, like every other policy.** While Valkey is down, each gateway still enforces the limit on its own, so N gateways allow up to N times the limit. For budgets in 5b the default is the opposite.
7. **Only endpoints that the gateway can measure are allowed** on an AI route. Everything else is refused, because it would be a way around the limit.
8. **Dollar budgets (5b) use calendar periods, not GCRA.** With GCRA and a burst of one month's budget, a tenant could spend almost twice the budget in the first month: the full burst plus a month of refill.

## 5a: Token limits

### Configuration

```yaml
routes:
  - path_prefix: /anthropic
    upstream: https://api.anthropic.com
    key: tenant                    # api_key or tenant
    policy: {name: ai-requests, rate: 60, period: 1m, burst: 20}   # requests, as on every route
    ai:
      format: anthropic            # or openai
      provider_key: anthropic      # sent from IV_PROVIDER_KEY_ANTHROPIC
      tokens: {name: ai-tokens, rate: 100000, period: 1m, burst: 200000}
      # optional, with these defaults:
      reserve_output: 4096
      weights: {input: 1, output: 1, cache_read: 0, cache_write: 1}
      response_timeout: 10m
      max_body: 32MiB
      allow_plaintext: false       # true = also send the provider's key over http://
```

A client only changes its base URL and its key: `https://gateway/anthropic` for Anthropic's SDKs, `https://gateway/openai/v1` for OpenAI's.

### Requests

1. **An `ai` block makes a route an AI route.** It needs `key: api_key` or `key: tenant`, because both the limit and the audit need an identity. Without the block, nothing changes.
2. **The path prefix is removed** before the request goes upstream: `/anthropic/v1/messages` becomes `/v1/messages`. Ordinary routes keep passing the full path.
3. **Allowed endpoints.** Anything else gets 403 `endpoint_not_allowed`, before any limit is charged.

    | Format | Limited by tokens | Passed with the request limit only |
    |---|---|---|
    | `anthropic` | `POST /v1/messages` | `POST /v1/messages/count_tokens`, `GET /v1/models`, `GET /v1/models/{id}` |
    | `openai` | `POST /v1/chat/completions`, `POST /v1/responses` | `GET /v1/models`, `GET /v1/models/{id}` |

    A Responses request with `background: true` gets 400 `background_not_supported`.
4. **The caller's key** is `X-API-Key`, or on an AI route also `Authorization: Bearer <key>`, which OpenAI's SDKs send. Both at once is a 400.
5. **The caller's key never reaches the provider.** The gateway removes `X-API-Key` and `Authorization` and sets the provider's own: `x-api-key` for `anthropic`, `Authorization: Bearer` for `openai`.
6. **The provider's key comes from the environment,** `IV_PROVIDER_KEY_<NAME>`, with the name from `provider_key` in upper case. It isn't in the config, because that is stored in Postgres and readable by every viewer.
    - Only variables with this prefix can be named. Otherwise someone who may change the config could send `IV_KEY_PEPPER` to an upstream of their choice.
    - The upstream of an AI route must use `https`, except on loopback or with `allow_plaintext: true`, for the same reason.
    - A missing key refuses the config, and names the variable.
7. **The body** is read completely, up to `max_body`, before the request is forwarded: the gateway needs `stream`, the output limit and the size. A body that isn't a JSON object gets 400 `bad_request_body`. So does one that has a field the gateway reads twice, or in another case (`Background`): the provider might use the other value.

### Reserve

8. **The estimate** is `input weight × estimated input + output weight × min(the request's output limit, reserve_output)`.
    - Estimated input: the bytes of all text, names and numbers in the body, divided by 4. Base64 data (images, files) counts as 1,600 tokens per item instead of by size: by size, one screenshot would look like a book.
    - Output limit: `max_tokens` (Anthropic); `max_completion_tokens`, else `max_tokens` (Chat Completions), times `n`; `max_output_tokens` (Responses). If it is missing, `reserve_output` counts.
9. **The reservation is never more than the burst.** So a request that is larger than the burst passes when the bucket is full, and the rest is charged afterwards. Otherwise it could never pass.
10. **Order:** the request limit first, then the token limit. A denial by either is a 429 with `Retry-After`. The rate-limit headers describe the policy that denied, or the request policy if the request passes.
11. **A denied request costs no tokens** in Valkey, and 1 in the node's own bucket, whatever it asked for. Today a denial by Valkey leaves the whole charge there. For a cost of 1 that is wanted, because it slows a flood down. For a cost of 5,000, a few retries would lock the node for minutes.
    - Exception: with `fail_open: false`, a request refused because Valkey answered after `store_timeout` may still have been counted there. The gateway can't tell, and a blind refund could erase the charges of others.
12. **`shadow: true`** on `tokens` counts denials without enforcing them, as elsewhere.

### Settle

13. **After the answer, the difference is charged or refunded.** The actual cost is the weighted sum of the four token kinds from the provider's `usage`.
14. **Kinds are normalised,** because the providers count differently. For Anthropic, each kind is the sum over `iterations` if that is larger:

    | Kind | Anthropic | OpenAI |
    |---|---|---|
    | input | `input_tokens` | prompt or input tokens **minus** cached and cache-write tokens |
    | cache_read | `cache_read_input_tokens` | `cached_tokens` |
    | cache_write | `cache_creation_input_tokens` | `cache_write_tokens` |
    | output (with reasoning) | `output_tokens` | completion or output tokens |

15. **A charge always succeeds,** also beyond the burst. The bucket is then in debt, and later requests wait until it has refilled.
16. **A refund never gives more than was taken:** the bucket can't become fuller than full.
17. **An answer that ends without usage** (the client left, the provider broke off) costs its input plus the larger of the reserved output and the output seen so far. A model can think for minutes without sending a byte, so the output seen alone would undercount.
    - Known limit: OpenAI reports the input only at the end. If a caller leaves early, content that the provider has stored (`previous_response_id`, `conversation`, file IDs) isn't in the estimate and so isn't charged.
18. **An error status from the provider** (not 2xx) refunds everything. Providers don't bill these.
19. **If the reservation may not have been counted in Valkey** (it failed open), the full cost is charged. At worst the reservation counts twice.
20. **Settling never delays or changes the answer.** The client has every byte before it starts. If it fails, a metric counts it, and the reservation stays.

### Answers

21. **Streams pass through unchanged and at once.** The gateway reads along and buffers at most one event.
22. **For streamed Chat Completions, the gateway asks for usage itself** by setting `stream_options.include_usage`. If the client hadn't asked for it, the extra chunk is removed again: many clients read `choices[0]` of every chunk.
23. **The upstream gets `Accept-Encoding: identity`,** so that usage is readable.
24. **An answer may take up to `response_timeout`,** headers included. Today the gateway gives up on headers after 30 seconds and cuts every answer after 60.
25. **Provider headers about the shared account** are removed: `anthropic-ratelimit-*`, `anthropic-organization-id`, `openai-organization`, as `x-ratelimit-*` already is. `retry-after` stays.
26. **Prompts and answers are never logged,** and neither are the provider's key or its error bodies.

### Operation

27. **Metrics:** `iv_ai_tokens_total{route, kind}` and `iv_ai_settlements_total{route, result}` with `exact`, `estimated`, `refunded` or `failed`. The model isn't a label: callers choose it, so it could grow without limit.
28. **The access log** gets `tokens_in`, `tokens_out` and `tokens_cached`.
29. **Shutdown:** `-drain-timeout` (default 10s, as today) sets how long open answers may finish. For AI traffic a rollout otherwise cuts every answer that takes longer. The chart sets it with `gateway.drainSeconds` and adapts `terminationGracePeriodSeconds`.
30. **The chart** takes provider keys as `gateway.providerKeys`, a list of names of existing Secrets, in the style of B47 in Phase 4.
31. **Mixed versions:** an older gateway refuses a config with an `ai` block and keeps its old one. So upgrade the gateways before activating such a config.

## 5b: Budgets in dollars (outline)

- A counter per tenant or key and calendar period (UTC day or month) in Valkey, in billionths of a dollar. It uses the same reserve and settle steps as 5a.
- Prices per model are part of the config. A request for a model without a price is refused, and so are options that change the price in a way the config doesn't cover.
- Fails closed by default. An exhausted budget is a 429 without a quick retry: `Retry-After` is the start of the next period.
- Budgets per tenant belong in the control plane, so that changing one doesn't need a new config version.
- Usage per tenant is readable through the admin API.

## 5c: MCP and `ratelimitd` (outline)

- An `mcp` block on a route, with a limit per tool name. The gateway reads `Mcp-Method` and `Mcp-Name`, compares them with the body, and refuses protocol versions before 2026-07-28, as the MCP specification advises.
- Tools can be allowed by name; everything else is refused.
- `ratelimitd` answers a `hits_addend` of 0 by checking without counting, and can charge after a response. Envoy needs both for token limits of its own.

## Threats added

| Threat | Control |
|---|---|
| A caller gets the provider's key | It is only in the gateway's environment and in the request to the provider. Never in a log, an error or an answer (B5, B6, B26) |
| Someone who may change the config sends the provider's key to their own server | **Not prevented:** whoever sets the upstream decides who gets the key. Admins are trusted, and the audit log names them. Other secrets are out of reach (B6) |
| A caller goes around the limit | Only measured endpoints (B3); an interrupted answer costs its reservation (B17) |
| A caller hangs up early to pay less | B17. The provider may still bill more than the reservation |
| Large bodies fill the memory | `max_body`, and the token check needs a valid key first. The request limit bounds how many are read at once per key |
| A huge or hostile answer | The gateway parses at most one event or 4 MiB. Of a larger one it reads the usage from the last 64 KiB, or else settles by estimate |
