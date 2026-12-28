# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

Requires Go 1.24+, Node 22+, and a Docker daemon (for running, not for tests).

```sh
make dev        # Go API on 127.0.0.1:8080 + Vite on :5173 (proxies /api), READ_ONLY=false. Sign in with "dev-token-change-me"
make test       # go vet + go test -race (backend) and tsc type-check (frontend)
make lint       # gofmt check (CI fails on unformatted Go)
make build      # builds frontend, then bin/docker-dashboard with it embedded
make image      # docker build -t docker-dashboard:local .

cd backend && go test -race ./internal/api -run TestName   # single Go test
cd frontend && npm run typecheck                            # no frontend test runner or linter exists
```

## Architecture

Single Go binary (standard library only, **no third-party Go modules** — keep it that way) serving a JSON API under `/api` and the embedded React SPA. One Docker host, configured via env vars (see README for the table).

- `backend/cmd/server/main.go` — config/env parsing and wiring.
- `backend/internal/docker` — hand-rolled Docker Engine API client over unix socket or TCP (`client.go`), log stream demuxing (`logs.go`), and the subset of API types used (`types.go`).
- `backend/internal/api` — `server.go` (Server struct, routing, middleware, caches for inspect/disk-usage, shutdown of log streams), `auth.go` (signed session cookie derived from the token, revocation list, per-client login throttling, CSRF header check), `handlers.go` (all endpoints).
- `backend/internal/attention` — the only copy of the "needs attention" rules. `/api/containers` returns the resulting reasons (`attention`: kind + text); the frontend displays them and must not re-derive them.
- `backend/internal/events` — follows the daemon's container events (reconnecting and resuming) and keeps an in-memory timeline per container ID. Listeners registered with `OnEvent` before `Run` get each event; the API uses one to drop stale inspect cache entries.
- `backend/internal/alerts` — `tracker.go` decides what is worth a message (pure, takes the time as an argument), `webhook.go` formats and posts it, `alerts.go` runs both. It reads containers through `api.Server.Attention`, so alerts and the page agree. The webhook URL is a secret: keep it out of logs and errors.
- `backend/internal/stats` — background sampler keeping ~1h of CPU/memory samples in memory (`collector.go`), plus seven days of 5-minute averages and peaks (`history.go`), held in memory and appended to one JSON-lines file per UTC day in `HISTORY_DIR`. The long history merges containers by name, so a recreated container continues its line.
- `backend/internal/registry` — Registry API v2 client (basic + bearer-token auth) for the Registry tab.
- `backend/internal/web` — `//go:embed all:dist`. If `dist/` has only `.gitkeep`, `web.FS()` returns nil and only the API is served.
- `frontend/` — React 19 + TypeScript + Vite, d3 for charts. `src/api.ts` is the single fetch wrapper (adds the required `X-Requested-With` header; dispatches an unauthorized event on 401); `src/types.ts` mirrors the backend JSON; `pages/` has one file per tab. Row actions go through `DataTable`'s `actions`, which returns `MenuEntry[]` (falsy entries are dropped, so `cond && {…}` works) rendered as a three-dots `ActionMenu`. The container menu and the viewers it opens (logs, timeline, inspect, top, diff) come from `useContainerMenu` in `pages/Containers.tsx`, shared with the Overview's attention list.

### Build coupling

Vite's `outDir` is `backend/internal/web/dist` (emptied on build, `.gitkeep` restored), so `npm run build` feeds the Go embed directly. Build the frontend before `go build` for a full binary; the `Dockerfile` does this in stages and ships a distroless image.

## Conventions worth knowing

- Every state-changing request must carry `X-Requested-With`; the frontend wrapper does this, so use it rather than raw `fetch`.
- Sign-in is always required; there is no auth-disabled mode. The token is `DASHBOARD_TOKEN` (≥16 chars), else `DASHBOARD_TOKEN_FILE`; if neither gives one, `loadToken` in `main.go` generates it, saves it to `DASHBOARD_TOKEN_FILE` when that is set, and prints it to the logs (that first start only; later starts log the file path). `docker-dashboard token` prints the configured token without generating one, for the distroless image, which has no shell.
- `READ_ONLY` defaults to `true` (the server refuses all writes unless it is set to `false`); new mutating endpoints must respect it.
- Container env vars must never be sent to the browser (stripped in the API layer), credential-looking volume driver options are redacted, and so are credential-looking arguments in `docker top` command lines.
- Daemon 4xx errors pass through with their status and message (`dockerError`); anything else becomes a 502. Routes use Go 1.22 patterns, so a literal segment such as `POST /api/containers/{id}/rename` takes precedence over `POST /api/containers/{id}/{action}`.
- CI (`.github/workflows/ci.yml`) runs gofmt, `go vet`, `go test -race`, `npm ci` and `npm run build`.
