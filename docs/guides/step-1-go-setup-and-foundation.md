# Step 1: Go setup, Go basics, repo foundation

[Docs index](../README.md) · Next: [Phase 1 plan](../superpowers/plans/2026-12-16-phase1-engine-and-gateway.md) (Task 2 onward)

**Goal:** by the end of Step 1:

- Go runs on your machine.
- You can read and write basic Go and its tests.
- The repo has a Go module, a licence and green CI.

That makes the repo ready for Phase 1 Task 2 (GCRA math).

**Time:** about 5–7 days at 2–3 h/day. Parts A and C take one sitting each; Part B is the learning.

**Status (16 Dec 2026):** Part A done (Go 1.27.5, golang.go extension, gopls/dlv/staticcheck, golangci-lint 2.16, govulncheck, pinact; Valkey 8.1 runs on port 6380). Part B exercises are solved in `D:\go-playground` (all pass; read them, then try changing them). Part C is done on branch `feat/foundation`. Local `-race` is unavailable because there's no gcc; CI runs it.

---

## Part A: Toolchain (≈ 30 min)

- [ ] **A1. Install Go (latest stable, 1.26 or newer).**
  ```powershell
  winget install --id GoLang.Go -e
  ```
  Close and reopen the terminal and VS Code so `PATH` updates, then run:
  ```powershell
  go version
  go env GOPATH
  ```
  Expected: `go version go1.2x.x windows/amd64` and a path like `C:\Users\<you>\go`.

- [ ] **A2. Add the VS Code Go extension.**
  ```powershell
  code --install-extension golang.go
  ```
  In VS Code, run `Ctrl+Shift+P` → **Go: Install/Update Tools**, select all, then OK. This installs `gopls` (language server), `dlv` (debugger) and `staticcheck`.

- [ ] **A3. Install the linter and the vulnerability checker.**
  ```powershell
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest
  go install golang.org/x/vuln/cmd/govulncheck@latest
  ```
  Check with `golangci-lint version` and `govulncheck -version`. If either says "not found", add `%USERPROFILE%\go\bin` to your user `PATH`.

- [ ] **A4. Check that Valkey runs** (needed from Task 4):
  ```powershell
  docker run --rm -d -p 6380:6379 --name iv-valkey valkey/valkey:8
  docker exec iv-valkey valkey-cli PING
  docker stop iv-valkey
  ```
  Expected: `PONG`. Host port **6380** is used because 6379 is taken by another project's Redis on this machine. Local integration tests use `VALKEY_ADDR=localhost:6380`; CI uses 6379.

**Done when:** `go version`, `golangci-lint version` and `valkey-cli PING` all work.

---

## Part B: Go basics for a Java/TS/Python developer (≈ 4–5 days)

Do the exercises in a scratch folder **outside the repo**, for example `D:\go-playground`. They're for learning, not for committing.

| Day | Learn | Source | Phase 1 task it unlocks |
|---|---|---|---|
| 1 | Packages, variables, functions, multiple returns, `for`, `if`, `switch`, `defer` | [Tour of Go: Basics](https://go.dev/tour/basics/1) + [Flow control](https://go.dev/tour/flowcontrol/1) | all |
| 2 | Structs, pointers, slices, maps, methods, **interfaces (implicit)**, errors | Tour: [More types](https://go.dev/tour/moretypes/1) + [Methods & interfaces](https://go.dev/tour/methods/1) | Task 2 (`Policy`, `Decision`, `Limiter`) |
| 3 | `go test`, **table-driven tests**, `t.Run`, `-race` | [Go by Example: Testing](https://gobyexample.com/testing-and-benchmarking), [Effective Go](https://go.dev/doc/effective_go) (Errors, Interfaces) | Tasks 2–3 |
| 4 | Goroutines, `sync.Mutex`, `context.Context` timeouts | Tour: [Concurrency](https://go.dev/tour/concurrency/1), [Go by Example: Context](https://gobyexample.com/context) | Tasks 3–4 |
| 5 | `net/http` handler, `httptest`, JSON, `go:embed` | [Go by Example: HTTP server](https://gobyexample.com/http-server), [`httptest` docs](https://pkg.go.dev/net/http/httptest) | Tasks 5–6 |

### Mental model: Go for a Java/TS developer

| Java / TS / Python | Go |
|---|---|
| `class Foo implements Bar` | `type Foo struct{...}`. Foo satisfies `Bar` automatically if it has the methods |
| `throw` / `try-catch` | return `(value, error)`; the caller writes `if err != nil { return ..., err }` |
| constructor | plain function `NewFoo(...) *Foo` |
| `public` / `private` | **Capitalised** name = exported, lowercase = package-private |
| `async`/`await`, threads | `go f()` starts a goroutine; protect shared state with `sync.Mutex` |
| null | zero values (`0`, `""`, `nil`); no `undefined` |
| npm / pip | `go mod init`, `go get`, `go.mod` + `go.sum` |
| Jest / pytest | `go test ./...`; test files end in `_test.go` |

### Exercises (each about 30–60 min, in the playground)

- [ ] **B1. Table-driven test.** Write `func Clamp(v, lo, hi int64) int64` and a `TestClamp` with 5 cases in a `[]struct{name string; v, lo, hi, want int64}` table, using `t.Run`. Run `go test -v`.
- [ ] **B2. Errors.** Write `func ParseRate(s string) (int64, time.Duration, error)` that parses `"10/s"`, `"100/m"` and `"5000/h"`, and returns an error for anything else. Test both the success and the error cases.
- [ ] **B3. Concurrency.** Write a `Counter` struct with a `sync.Mutex` and a `map[string]int`, plus a method `Inc(key string) int`. Write a test that starts 100 goroutines incrementing one key (use `sync.WaitGroup`) and asserts 100. Run `go test -race`. Then remove the mutex and watch `-race` catch the bug.
- [ ] **B4. Context timeout.** Write `func SlowOp(ctx context.Context) error` that waits 50 ms or returns `ctx.Err()`. Test it with a 5 ms `context.WithTimeout` and expect `context.DeadlineExceeded`. This is exactly how the Valkey call times out in Task 4.
- [ ] **B5. HTTP.** Write a handler that returns `429` with the JSON body `{"error":"rate_limited"}` on the 3rd call. Test it with `httptest.NewRecorder`.

**Done when:** B1–B5 pass with `go test -race ./...` and you can explain to me (or the reviewer) why `-race` flagged B3 without the mutex.

---

## Part C: Repo foundation (Phase 1 Task 1, ≈ 2 h)

Work in `D:\Infinity Void` on a feature branch:

```powershell
git switch -c feat/foundation
```

- [ ] **C1. Go module.**
  ```powershell
  go mod init github.com/Adarsh619/infinity-void
  ```
  `go.mod` should say `go 1.26` (or your installed version).

- [ ] **C2. Licence and policy files.**
  - `LICENSE`: the Apache-2.0 text. On GitHub: *Add file → Create new file → name it `LICENSE` → "Choose a license template" → Apache 2.0*. Or copy the text from <https://www.apache.org/licenses/LICENSE-2.0.txt>.
  - `SECURITY.md`: report vulnerabilities through GitHub **private vulnerability reporting**; only the latest release is supported.
  - `.gitignore`: Go defaults (`*.exe`, `*.test`, `*.out`, `/bin/`, `coverage.*`) and `.env`.

- [ ] **C3. Placeholder package so CI has something to test.** `internal/limiter/doc.go`:
  ```go
  // Package limiter holds the Infinity Void rate-limit engine.
  package limiter
  ```

- [ ] **C4. CI workflow:** `.github/workflows/ci.yml`
  ```yaml
  name: ci
  on: [push, pull_request]
  permissions:
    contents: read
  jobs:
    test:
      runs-on: ubuntu-latest
      steps:
        - uses: actions/checkout@v7
        - uses: actions/setup-go@v7
          with: { go-version-file: go.mod }
        - run: test -z "$(gofmt -l .)"
        - run: go vet ./...
        - run: go test -race -cover ./...
    lint:
      runs-on: ubuntu-latest
      steps:
        - uses: actions/checkout@v7
        - uses: actions/setup-go@v7
          with: { go-version-file: go.mod }
        - uses: golangci/golangci-lint-action@v9
    integration:
      runs-on: ubuntu-latest
      services:
        valkey:
          image: valkey/valkey:8
          ports: ["6379:6379"]
      steps:
        - uses: actions/checkout@v7
        - uses: actions/setup-go@v7
          with: { go-version-file: go.mod }
        - run: go test -race -tags=integration ./...
          env: { VALKEY_ADDR: "localhost:6379" }
  ```
  Then pin actions to commit SHAs (Scorecard "Pinned-Dependencies"):
  ```powershell
  go install github.com/suzuki-shunsuke/pinact/cmd/pinact@latest
  pinact run
  ```
  Done: latest majors as of 16 Dec 2026 are checkout v7, setup-go v7 and golangci-lint-action v9, now pinned to SHAs in the repo's `ci.yml`.

- [ ] **C5. Dependabot:** `.github/dependabot.yml`, weekly, for `gomod`, `github-actions` and `docker`.

- [ ] **C6. Verify locally.**
  ```powershell
  gofmt -l .
  go vet ./...
  go test -race ./...
  golangci-lint run
  ```
  Expected: no output from `gofmt`, and `ok`/`no test files` from the rest.

  On Windows, `-race` needs a C compiler (cgo). If it fails with `cgo: C compiler "gcc" not found`, run `go test ./...` locally and rely on CI for `-race`, or install `winget install -e --id MSYS2.MSYS2` and add its `mingw64\bin` to your PATH.

- [ ] **C7. Commit with sign-off and push the branch.**
  ```powershell
  git add .
  git commit -s -m "chore: init Go module, Apache-2.0 licence, CI"
  git push -u origin feat/foundation
  ```
  Open a PR on GitHub and check that the CI jobs go green. Then merge.

- [ ] **C8. Turn on GitHub settings** (owner-only; matches the Notion Security Checklist):
  - Settings → Code security → **Secret scanning** + **Push protection** on; **Dependabot alerts** on; **Private vulnerability reporting** on.
  - Settings → Rules → new branch ruleset on `main`: block force-push and deletion, require a PR and the `test` status check.
  - Confirm 2FA is on for your GitHub account.

**Done when:** the PR is merged, CI is green on `main`, and the branch ruleset is active.

---

## After Step 1

- Tick **"Repo foundation: module, licence, CI"** as Done in the Notion **Infinity Void Roadmap**.
- Update these Security Checklist rows: *GitHub Actions least privilege*, *Protect main*, *Secret scans*, *Package alerts*, *2FA*.
- Continue with [Phase 1 plan → Task 2](../superpowers/plans/2026-12-16-phase1-engine-and-gateway.md#task-2-gcra-core-types-and-math). Your B1 and B4 exercises are the warm-up for it.
