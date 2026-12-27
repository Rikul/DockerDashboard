# Docker Dashboard

A self-hosted web dashboard for one Docker host. It covers containers, images, volumes and networks, plus a private registry.

- **Overview**: running and stopped containers, a list of what needs attention (restart loops, failing health checks, crashes, OOM kills, memory near its limit), disk use, reclaimable space, memory against limits, and CPU and memory over the last seven days.
- **Containers**: search, filter and sort. Start, stop, restart, pause, remove, rename (click the name), live logs (follow, filter, download), inspect, processes (top) and file changes (diff).
- **Images**: size, age, which are in use, unused and dangling. Pull, update a tag, remove, prune.
- **Volumes**: size, which container mounts each one, anonymous vs named. Create, inspect (driver options with credentials redacted), delete, prune.
- **Networks**: subnet, gateway, attached containers. Create, inspect, connect and disconnect containers, remove, prune.
- **Registry**: tags in any Registry API v2 registry (distribution, Harbor, GitLab, GHCR…) with size, build date and platforms. Pull to the host, delete a tag.

**Stack:** Go (standard library only, no third-party modules) and React 19 + TypeScript (Vite, d3 for charts). Everything ships as one static binary with the frontend embedded, in a distroless image.

## Quick start

```sh
docker compose up -d --build
docker compose logs dashboard   # the generated sign-in token is printed here
```

Open <http://localhost:8080> and sign in with that token. It is saved in the `dashboard-data` volume, so it stays the same across restarts and upgrades. Only that first start prints it; later starts log where it is saved. Lost it? `docker compose exec dashboard /docker-dashboard token` prints it again; `docker compose down -v` deletes the volume so a new one is generated on the next start. The compose file never reads the token from `.env`.

The dashboard starts **read-only**. To start, stop, remove, pull and so on, set `READ_ONLY: "false"` in `docker-compose.yml` and run `docker compose up -d` again.

## Development

Requirements: Go 1.24+, Node 22+, and a Docker daemon.

```sh
make dev     # Go API on 127.0.0.1:8080 + Vite on :5173 (proxying /api), writes enabled. Token: dev-token-change-me
make test    # go vet, go test -race, TypeScript type-check
make build   # bin/docker-dashboard with the frontend embedded
```

Running the backend on its own without building the frontend first serves the API only and logs a warning.

## Configuration

| Variable | Default | |
|---|---|---|
| `DASHBOARD_TOKEN` | generated | Shared secret for signing in, at least 16 characters. Sign-in can't be turned off. Not passed through by the compose file, which uses the generated token instead; useful when running the binary directly. |
| `DASHBOARD_TOKEN_FILE` | `/data/token` in compose | Read the token from this file (e.g. a Docker secret) when `DASHBOARD_TOKEN` is empty. If the file doesn't exist, a random token is generated, saved there and printed to the logs. With neither variable set, a new token is generated and printed on every start. |
| `READ_ONLY` | `true` | Refuses every change; viewing and logs still work. Set `false` to allow changes. |
| `LISTEN_ADDR` | `:8080` | Address the server listens on. |
| `DOCKER_HOST` | `unix:///var/run/docker.sock` | `unix://…` or `tcp://host:2375`. TLS to the daemon isn't supported yet. |
| `STATS_INTERVAL` | `5s` | How often CPU and memory are sampled. One hour of samples is kept in memory. |
| `HISTORY_DIR` | `/data/history` in compose | Where seven days of CPU and memory history are saved, as 5-minute averages and peaks. One JSON-lines file per UTC day, about 60 KB per running container; older files are deleted. When empty, or if the directory can't be written, the history is kept in memory and lost on restart. |
| `REGISTRY_URL` | | Registry for the Registry tab, e.g. `https://registry.example.com`. |
| `REGISTRY_USERNAME` / `REGISTRY_PASSWORD` | | Registry credentials. Basic and bearer-token auth both work. They are also passed to the daemon when pulling from that registry. |
| `DEBUG` | `false` | Verbose logs. |

## Security

**Access to the Docker socket is root on the host.** Anyone who can sign in to this dashboard can, in effect, control the machine once writes are enabled. Defaults are set with that in mind:

- Sign-in is always required, and the server won't start without a token of at least 16 characters.
- The server is read-only unless `READ_ONLY=false` is set.
- The session is an `HttpOnly`, `SameSite=Strict` cookie signed with a key derived from the token, so the token itself is never stored in the browser. The server enforces its 7-day lifetime, signing out revokes that session, and changing the token signs everyone out. Revocations are kept in memory, so a restart forgets them (the sessions still expire).
- Every write must carry an `X-Requested-With` header, which protects against cross-site requests. Repeated wrong tokens (at login or as a bearer token) are answered more and more slowly, counted per client address (per /64 for IPv6), and one address's attempts are checked one at a time. If an attacker fills the 4096 tracked addresses with recent failures, new addresses are spread over 64 shared buckets, so a new client may then share a wait with an attacker. Behind a reverse proxy every client shares the proxy's address, so they share that slowdown.
- Responses carry a strict Content-Security-Policy, `X-Frame-Options: DENY` and `nosniff`.
- Container environment variables are never sent to the browser.
- Compose binds the port to `127.0.0.1`.

Before exposing it to a network:

1. Put it behind HTTPS (Caddy, Traefik, nginx). The cookie gets `Secure` when `X-Forwarded-Proto: https` is set.
2. Leave `READ_ONLY` on for viewers. If some people need to make changes, run a second instance with `READ_ONLY=false` and a different token for them.
3. Consider the [socket proxy](docker-compose.yml) setup, which limits which Docker API calls are possible at all. Mounting the socket `:ro` does **not** do this.

Scripts can call the API with `Authorization: Bearer $DASHBOARD_TOKEN`.

## API

All endpoints are under `/api` and return JSON.

| Method | Path | |
|---|---|---|
| GET | `/session`, POST `/login`, `/logout` | Sign-in |
| GET | `/system`, `/stats?minutes=60` | Host info, CPU and memory samples of the last hour |
| GET | `/stats/history?hours=24&sort=cpu&top=5` | Averages and peaks for up to 168 hours, including removed containers. `sort` is `cpu` or `mem`, by highest average |
| GET | `/containers`, `/containers/{id}` | List (with live CPU and memory), inspect |
| GET | `/containers/{id}/logs?tail=200&follow=1&timestamps=0` | Server-Sent Events, one JSON line per event |
| GET | `/containers/{id}/top` · `/containers/{id}/diff` | Processes (`docker top`; 409 unless running), file changes against the image (`docker diff`) |
| POST | `/containers/{id}/{start,stop,restart,pause,unpause,kill}` | Lifecycle |
| POST | `/containers/{id}/rename` `{"name"}` | Rename |
| DELETE | `/containers/{id}?force=&volumes=` · POST `/containers/prune` | Remove |
| GET | `/images`, `/images/{id}` · POST `/images/pull` `{"ref"}` · DELETE `/images/{id}` · POST `/images/prune?all=` | Images |
| GET, POST | `/volumes` · GET, DELETE `/volumes/{name}` · POST `/volumes/prune?all=` | Volumes |
| GET, POST | `/networks` · GET, DELETE `/networks/{id}` · POST `/networks/{id}/{connect,disconnect}` · POST `/networks/prune` | Networks |
| GET | `/registry?refresh=` · DELETE `/registry/{repo}?tag=` | Registry |

## Layout

```
backend/
  cmd/server/          entry point and configuration
  internal/docker/     Engine API client over the Unix socket (+ log demultiplexing)
  internal/stats/      CPU/memory sampler, an hour in memory and seven days on disk
  internal/registry/   Registry API v2 client (catalog, tags, manifests, delete)
  internal/api/        HTTP handlers, auth, SSE log streaming
  internal/web/        embeds the built frontend
frontend/
  src/pages/           one file per tab
  src/components/      table, charts, log viewer, dialogs
  src/api.ts, types.ts typed client for the API
```

## Not yet

- Vulnerability scanning and image signatures for registry tags (planned via Trivy or Docker Scout).
- Several hosts, and TLS to remote daemons.
- Creating containers or compose stacks from the UI.
- Exec / terminal into a container.
