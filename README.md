# lotof.lib.gossiper

`gossiper` is the shared Go library of the LOTOF platform. Every Go service (gateways `*.gtw`, microservices `*.msvc.*`, Pages edge) imports it for the parts that must not drift between repositories: server baselines, gRPC transport, tenant bookkeeping, background jobs, plan limits, observability, secrets hashing, pagination and the MCP endpoint for AI clients.

```bash
go get github.com/pieceowater-dev/lotof.lib.gossiper/v2
```

Module path: `github.com/pieceowater-dev/lotof.lib.gossiper/v2` (Go 1.27). Licence: MIT. What changed in each release, behaviour changes first: [CHANGELOG.md](CHANGELOG.md).

## Versioning

Every push to `main` without `[skip ci]` runs the `checks` job of `.github/workflows/release.yml` on a GitHub-hosted runner (the repository is public): `go mod tidy` must leave `go.mod`/`go.sum` unchanged, `go vet`, `staticcheck`, `gosec`, `govulncheck`, `go test ./...`. A release is made only on purpose:

1. Add the entry to `CHANGELOG.md`: behaviour changes under "Behaviour changed", then "Added", "Deprecated".
2. Put the marker in the subject line of the last commit of the push:
   - `[release]`: the next patch, `v2.X.Y` → `v2.X.Y+1`, for fixes that change nothing for the caller;
   - `[release minor]`: the next minor, `v2.X.Y` → `v2.X+1.0`, for a new API or any behaviour change.
3. Push. When the checks pass, the `tag` job tags exactly that commit. It refuses a commit that is not ahead of the last release and a tag that already exists, and does nothing for a commit that already has a tag. A failed run can be re-run from the Actions page.

Every other commit is checked but not released; documentation-only commits carry `[skip ci]` and are not even checked. A pushed tag cannot be un-published and every service builds against what is tagged, so run the same checks locally first (see Development). The module stays at `v2`: changes are additive, and old functions keep their signatures and behaviour until the services have moved off them.

## What is inside

| Package / file | Purpose |
|---|---|
| `gossiper.go` | Public facade: `NewServerManager`, `NewGRPCServ`, `NewRESTServ`, `OpenDB` (and the older `NewDB`, which exits on an error), `NewTransportFactory`, filter/sort/pagination helpers, `EnsureTenantSchema`, AES-256 helpers, observability wrappers |
| `client.go` | Typed gRPC clients: `NewClient`, `NewClientConn`, `ClientDialOptions`, retry policies, `DefaultCallTimeout` |
| `grpcserver.go` | `NewGRPCServer(interceptors...)` and `NewGRPCServerWithConfig(cfg)`: baseline inbound gRPC server (see below) |
| `grpcauth.go` | Service-to-service auth, header `x-service-auth`, modes `enforce` and `report`: `NewServiceAuth` (unary and stream), `ServiceAuthClientInterceptor`, `NewServiceAuthServerInterceptor` (returns an error) and `ServiceAuthServerInterceptor[WithMode]` (stops the process instead); `RequireSecretEnv` / `SecretEnv` |
| `grpcerror.go` | `InternalError`: logs the real error, returns a generic `Internal` status |
| `readiness.go` | `WatchReadiness`, `PingDatabase`: separate `readiness` health service so a database outage removes pods from rotation without restarting them |
| `tx.go` | `InTx`, `InTxSchema`, `ContextWithTx`, `DBFromContext`: transactions carried in the context, per-tenant schema variant |
| `pagination.go` | `ClampPage`, `ClampPageLength`, `ClampOffset` |
| `tzdata.go` | Embeds the time zone database, so `time.LoadLocation` works in images without `/usr/share/zoneinfo` |
| `appkit/` | `Run`/`RunWith`/`RunE`: the `main` loop with signal handling and the masking default logger; env and DSN helpers |
| `tenancy/` | Per-tenant schemas and migration bookkeeping: `Manager`, `Control`, `Warmup`, `ComputeTargetVersion` |
| `jobs/` | Periodic background work, once per interval across replicas (see below) |
| `planlimits/` | Enforcement of tariff caps forwarded by the gateways (see below) |
| `observability/` | Structured logs with masked personal data, OpenTelemetry tracing |
| `httpx/` | Fiber helpers: CORS, CSRF guard, auth cookies, rate limits, health and readiness routes, client address |
| `secrets/` | bcrypt hashing for PINs and short secrets, with verification of legacy hashes |
| `mcpkit/`, `mcpkit/oauth/` | MCP endpoint and OAuth sign-in for AI clients |
| `internal/` | PostgreSQL (GORM), servers, gRPC transport, tenant schema creation |
| `cmd/` | `gossiper` CLI entry point and a runnable `example` |

## Servers

```go
sm := gossiper.NewServerManager()

auth, err := gossiper.NewServiceAuth(secret, gossiper.ServiceAuthEnforce, "/grpc.health.v1.Health/", "/grpc.reflection.")
if err != nil {
    return err
}
grpcSrv, health := gossiper.NewGRPCServerWithConfig(gossiper.GRPCServerConfig{
    ServiceAuth: auth,
    Unary:       []grpc.UnaryServerInterceptor{myInterceptor},
})
sm.AddServer(gossiper.NewGRPCServ("50051", grpcSrv, func(s *grpc.Server) { /* register services */ }))

ready := httpx.NewReadiness().Add("database", gossiper.PingDatabase(db))
sm.AddServer(gossiper.NewRESTServ("8080", fiber.New(httpx.FiberConfig()), func(app *fiber.App) {
    httpx.RegisterHealthRoutesReady(app, "my-service", ready)
}))

sm.StartAll()
defer sm.StopAll()
```

Both gRPC constructors give every service the same baseline:

- keepalive `MaxConnectionAge` 15 min with a 15 s grace, client pings accepted every 10 s. This is a mitigation for a `golang.org/x/net` HPACK panic that can crash calling gateways on long-lived connections;
- recovery outermost on the unary and the stream chain, so a panic becomes `codes.Internal`, then the error sanitizer (a non-status error becomes a bare `Internal` and is logged);
- the standard gRPC health service (starts `NOT_SERVING`, the caller flips it to `SERVING`) and, with `GRPC_REFLECTION_ENABLED`, server reflection.

`NewGRPCServer(interceptors...)` takes unary interceptors only, which cannot check a stream, so it refuses streaming calls other than health and reflection with `Unimplemented`. `NewGRPCServerWithConfig` with a `ServiceAuth` applies the same service-auth check to unary and streaming calls.

`httpx.RegisterHealthRoutes` / `MountHealth` serve `/health`, `/health/live` and `/health/ready`. `/health/ready` reflects the checks registered on an `httpx.Readiness` (`RegisterHealthRoutesReady`, `MountHealthReady`): 200 with no checks, 503 while one fails, check names in the body, never the error text. Results are cached for a second and checks time out after 2 s. Register only the service's own dependencies, such as its database: a remote service that is down must not take this one out of rotation too.

`httpx.RateLimit` keys its buckets by `httpx.ClientKey`: the client address, IPv6 clients by their /64 network. The buckets live in the pod, so N replicas allow N times the configured budget and a restart refills them; set limits with that in mind. Service-own limiters should use `httpx.ClientKey(c)` (or `AddressKey(ip)`) rather than the bare `ClientIP`.

## gRPC clients

```go
client, conn, err := gossiper.NewClient(addr, pb.NewCatalogServiceClient,
    gossiper.WithCallTimeout(5*time.Second),         // DefaultCallTimeout (10 s) otherwise
    gossiper.WithRetryPolicy(gossiper.StrictRetryPolicy()))
if err != nil {
    return err
}
defer conn.Close()
resp, err := client.GetEntry(ctx, req)               // a typed call, checked by the compiler
```

`NewClient`, `NewClientConn` and `ClientDialOptions` build the platform connection: plaintext inside the cluster, OTel trace propagation, `ClientKeepalive`, the interceptors registered with `RegisterClientUnaryInterceptor` (skip them with `WithoutRegisteredInterceptors`), extra ones from `WithUnaryInterceptors`, then the default deadline and the retry. The registry is safe for concurrent use and warns when an interceptor is registered after connections were dialled.

Deadlines: a call whose context has no deadline gets `DefaultCallTimeout`, 10 s, on these connections and on `Transport.Send`. Connections from the older `CreateClient` and `WithClientInterceptors` keep 60 s (`DefaultCallDeadline`) until the services have moved off them. Long operations set their own deadline on the call's context.

Retries happen only after `codes.Unavailable`, up to three attempts in all. `DefaultRetryPolicy` (what every connection has always had) repeats read-named methods (`Get…`, `List…`, `Find…`, `Check…`, `Verify…` and the like) and methods marked `option idempotency_level = NO_SIDE_EFFECTS;` or `IDEMPOTENT` in proto, except `DefaultRetryDeny()`. `StrictRetryPolicy` ignores names: only marked methods, `RetryPolicy.Allow`, or a call made with `gossiper.RetryOnUnavailable()` are repeated. `gossiper.NoRetry()` turns retries off for one call. `Transport.Send`, which finds the method by name at run time, is deprecated.

## Multi-tenancy

Each business gets its own PostgreSQL schema per application, reached through the service's own connection with `SET LOCAL search_path` (`InTxSchema`). The library creates the schema only (`EnsureTenantSchema`, `tenancy.Manager`): no per-tenant roles or grants, so the database user needs no `CREATEROLE`. `tenancy.Control` records which tenant is at which schema version, who may migrate it right now, and retries with backoff. `ComputeTargetVersion(models)` hashes the AutoMigrate models, so the migration gate notices schema drift without a hand-bumped constant. `tenancy.Warmup` triggers lazy migration asynchronously, with a panic guard.

## Background jobs (`jobs`)

```go
if err := jobs.Start(ctx, db, "catalog.sync", 6*time.Hour, svc.SyncCatalog,
    jobs.WithRetry(10*time.Minute)); err != nil {
    return err // only for invalid arguments
}
```

A job runs at most once per interval across all replicas and never twice at the same time. The schedule lives in `public.gossiper_job_schedule` (created on first use), so a restart does not repeat a run before its time. A replica takes a session advisory lock for the job, moves `next_run_at` one interval ahead, runs the function and records `last_error`. A failed run waits for the next interval unless `WithRetry` brings it forward; a run is bounded by `WithTimeout` (the interval by default) and is cancelled with `jobs.ErrLockLost` should the lock's connection break. `Every` is the blocking form, `RunOnce` one attempt for a service that keeps its own loop. Job names are unique per database; jobs belong in the services that own the data, not in gateways.

## Plan limits (`planlimits`)

The gateway asks Capital for the namespace's plan limits and forwards them on capped create calls as the `plan-limits-bin` gRPC header: a JSON object, either `{"features":[{"key":"max_staff","value":3}]}` or flat `{"max_staff":3}`, `"{}"` for a plan without caps (`planlimits.AppendOutgoing`). The product core checks before it creates:

```go
if err := planlimits.EnforceCount(ctx, "max_staff", func() (int64, error) { return repo.CountStaff(ctx) }); err != nil {
    return nil, err
}
```

A missing key or a value of 0 or below is no cap ("limit 0 = unlimited"); rows already over the cap stay and only a new one is refused, with `ResourceExhausted` and the stable text `plan limit reached: max_staff (3 of 3). Upgrade the plan to add more`. A gRPC call that carries no limits is refused (`Unavailable`, text starting with `plan_limits_unknown`) unless it is marked internal: another service marks its calls with `planlimits.InternalCallsInterceptor("<service>")` (registered once) or `OutgoingInternal(ctx, caller, reason)`, which send `plan-limits-internal: <caller>: <reason>`; the core's own background work uses `planlimits.Internal(ctx, reason)`. Exemptions are logged. Adopt it in this order: callers register `InternalCallsInterceptor`, the core enforces with `planlimits.New(planlimits.ReportMissing())` and watches the "plan limits missing" warnings, then drops `ReportMissing`. `PLAN_LIMITS_MISSING=report` turns refusals into warnings without a rebuild.

## Observability

`InitObservability(ctx, cfg)` returns a `slog` logger, a tracer and a shutdown function. Logs are JSON in production and text in development (`ENVIRONMENT` = `development`, `dev`, `local`, `test`); `LOG_FORMAT=json|text` overrides. E-mail addresses and phone numbers are masked in messages, string attributes and error texts (`observability.MaskPII`, `NewMaskingHandler`); `appkit.Run` makes sure the default logger masks too, which covers the standard `log` package (`appkit.WithoutLogger()` opts out). Spans are exported over OTLP/HTTP only when `Config.OtlpEndpoint` is set; without it trace and span IDs are still assigned, so logs stay correlatable. Plug the Fiber middleware and the gRPC server/client interceptors in to get `request_id`, W3C trace context propagation across services, and `tenant`/`user` fields in log lines.

How a request is followed:

- **The ID itself.**
  - The gateway takes the caller's `X-Request-ID` if it is a valid ID (`ValidRequestID`), otherwise it makes one.
  - It returns the ID in the `X-Request-ID` response header.
  - It passes the ID and the W3C `traceparent` to every gRPC call. A service down the line logs with the same `request_id` and `trace_id`.
  - The ID is also the span attribute `request.id`, so an ID from a user's error message leads to the trace.
- **Log lines carry it on their own when logged with the request's context:** `slog.InfoContext(ctx, ...)`, `logger.WarnContext(ctx, ...)` or `observability.LoggerFromContext(ctx, logger)`. A plain `slog.Info(...)` has no request to name.
- **Background work gets an ID too.**
  - `jobs` runs and tenant warmup passes get their own request ID and root span.
  - Your own goroutines and consumers start one with `observability.StartBackground(ctx, "what it does")`. Call the returned function with the error when the work is done.
- **Log levels follow the outcome.**
  - A gRPC call that ends in a server fault (Internal, Unavailable, Unknown, DeadlineExceeded, Unimplemented, DataLoss) is ERROR.
  - A refusal or a missing record is a normal outcome: INFO on the server, WARN on the client.
  - `latency_ms` is in milliseconds. `remote_ip` is the visitor behind the load balancer (`httpx.ClientIP`).
- **Where spans go.**
  - `OTEL_EXPORTER_OTLP_ENDPOINT` set to `host:port` or `http://host:port` sends them to a collector in the cluster.
  - Set to `https://host/base` it sends them to a hosted backend over TLS, at `/base/v1/traces`. Put its API key in `OTEL_EXPORTER_OTLP_HEADERS`, e.g. `authorization=Basic ...`.
  - Sampling follows the caller; `TRACE_SAMPLE_RATIO` decides only for traces that start in the service.

## MCP for AI clients (`mcpkit`)

`mcpkit` is the shared half of an MCP endpoint (Claude, ChatGPT and other clients) so a service writes only its own tools. It is built on the official `modelcontextprotocol/go-sdk` and is used by the gateways of Pages, Menu, Plans, Contacts, Goods, Issues and Atrace.

- Streamable HTTP, stateless handler with a capped request body.
- Authentication by access key (`Authorization: Bearer lpt_...`) resolved through a `Resolver` interface (in production the keys live in Hub and gateways resolve them there).
- A brake on guessing keys per client address (IPv6 per /64), a `401` carrying `resource_metadata` so a client can start its own sign-in, and one log line per tool call (who, which tool, outcome; arguments are never logged).
- `Principal`: namespace, user, optional site binding, scopes, and an optional `Role` (the key creator's role in the product).
- `AddTool(srv, principal, class, tool, handler)`: tools are registered behind a permission class, `Read`, `Write` or `Act` (scope `publish`), checked before the handler runs, so a tool cannot forget its check.
- gRPC errors are converted into plain messages a model can act on.

The optional `mcpkit/oauth` package adds the sign-in server for AI clients: dynamic client registration, authorize (redirects to your consent page), token endpoint with PKCE, sealed one-time authorization codes (spent by the first exchange attempt, right or wrong), tokens that state `expires_in` (90 days). It needs only a `KeyIssuer` from you. Spent codes are remembered in the pod; with more than one replica set `Server.UsedCodes` to a shared `CodeStore` (a Redis `SET NX` with the code's expiry, for example) so a code is spent once across all of them.

```go
cfg := &mcpkit.Config{
    Name: "lota-menu", Instructions: "Manage a menu...",
    MetadataURL: "https://<host>/api-menu/.well-known/oauth-protected-resource", // omit without OAuth
    Resolver: mcpkit.ResolverFunc(func(ctx context.Context, secret string) (*mcpkit.Principal, error) {
        // return nil, nil for a bad key (401); return an error when identity is down (503)
    }),
    Register: func(srv *sdk.Server, p *mcpkit.Principal) {
        mcpkit.AddTool(srv, p, mcpkit.Read, &sdk.Tool{Name: "list_items", Description: "List items."}, listItems)
    },
}
mux.Handle("/mcp", cfg.Handler())
```

For OAuth: `oa := oauth.New(secret, publicURL, consentPageURL)`, mount `oa.Handler()` at `/.well-known/*` and `/oauth/*`, and in the consent page backend call `oa.Approve(ctx, issuer, req)` or `oa.Deny(...)`. Tests can build the server for one principal with `cfg.NewServer(p)` and call every tool over `sdk.NewInMemoryTransports()` to prove each tool checks its permission (see `mcpkit/mcpkit_test.go`).

## Secrets

`secrets` hashes PINs and short secrets with bcrypt (per-secret salt, tunable cost). Hashes from the old unsalted-MD5 scheme still verify (`IsLegacyHash`), so callers can re-hash on the first successful use. `GeneratePIN`, `ValidatePINFormat`, `Hash`, `Verify` are the entry points.

The MD5 branch has an end: every accepted MD5 hash is logged and counted (`LegacyMD5Stats`), and `SECRETS_MD5_CUTOFF` (a day such as `2027-03-01`, or an RFC 3339 time; `SetLegacyMD5Cutoff` in code) switches it off from that moment. After the cutoff an MD5 hash never verifies and its owner needs a reset, so set it only once the services report no MD5 hashes left. With no cutoff nothing changes.

## Environment

Secrets read through `RequireSecretEnv`/`SecretEnv` and the service-auth secret may be empty only when `ENVIRONMENT` is `development`, `dev`, `local` or `test`. An empty `ENVIRONMENT` counts as production inside Kubernetes (`KUBERNETES_SERVICE_HOST` is set) and as development elsewhere, with a warning; set it explicitly in both places. Other variables the library reads: `LOG_FORMAT`, `LOG_LEVEL` (appkit's default logger), `GRPC_REFLECTION_ENABLED`, `PLAN_LIMITS_MISSING`, `SECRETS_MD5_CUTOFF`.

## Development

```bash
go build ./...
go vet ./...
go test ./...
GOSSIPER_TEST_PG_DSN="postgres://user:password@127.0.0.1:5432/throwaway?sslmode=disable" go test -p 1 ./...
```

The Postgres tests (tenant schemas, jobs, connection handling) run only when `GOSSIPER_TEST_PG_DSN` points at a throwaway database; `-p 1` because some of them create and drop schemas. Run `go mod tidy` before committing; the checks fail on a dirty diff. CI also runs `staticcheck`, `gosec` and `govulncheck`, with the latest Go 1.27 patch. `go run ./cmd/example` starts a small demo server.

## Contributing

Keep changes additive and covered by tests; every service pins a tag and all of them build against whatever is tagged last. A behaviour change needs a minor release and a line under "Behaviour changed" in `CHANGELOG.md`. Do not commit secrets or environment-specific values.

## Author

pieceowater-dev
