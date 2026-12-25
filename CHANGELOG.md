# Changelog

Releases are made on purpose only (see "Versioning" in the README): a minor
version when the API grows or behaviour changes, a patch version for fixes that
change nothing for the caller. Every entry lists behaviour changes first, so a
service owner can tell from this file whether an update needs a look before it
ships. Releases up to v2.0.114 were tagged on every push and have no entries
here; read `git log` for them.

## v2.2.0 (2026-12-25)

Tracing and correlation IDs end to end. Nothing to change in a service: bump
the version and the new log fields and spans appear.

### Behaviour changed

- **Log lines logged with a context carry the request's IDs.**
  - Every platform logger adds them: `NewLogHandler`, which is used by `observability.Init`, `appkit` and `InitLogger`.
  - The fields are `request_id`, `trace_id`, `span_id`, `tenant` and `user`, taken from the context of `slog.InfoContext(ctx, ...)`, `logger.ErrorContext(ctx, ...)` and the like.
  - A field the line or the logger already has (`LoggerFromContext`, `Logger.With`) is not added twice.
  - Lines logged without a context are unchanged.
- **A caller's request ID must look like one.**
  - `FiberMiddleware` and `GRPCServerInterceptor` keep an incoming `X-Request-ID` (or `X-Correlation-ID`) only if it is 8–128 characters of letters, digits, `-`, `_`, `.` and `:` (`ValidRequestID`).
  - Any other value gets a fresh ID. A browser could otherwise write anything into every log line of its request.
- **A refused gRPC call is not an error.**
  - Server side (`GRPCServerInterceptor`):
    - only server faults are logged at ERROR as "grpc request failed" and mark the span failed: Internal, Unavailable, Unknown, DeadlineExceeded, Unimplemented and DataLoss;
    - NotFound, PermissionDenied, InvalidArgument and the other codes are logged at INFO as "grpc request completed", with `grpc_code` and `error`.
  - Client side (`GRPCClientInterceptor`):
    - a successful call is logged at DEBUG, it was INFO. The called service logs it with the same IDs;
    - a refused call is logged at WARN;
    - a server fault is logged at ERROR.
- **`latency_ms` is in milliseconds now.**
  - It used to be nanoseconds under a milliseconds name, because `slog.Duration` writes nanoseconds: 8942373 meant 8.9 ms.
  - It is now a float with microsecond precision.
  - gRPC lines, server and client, carry it as well.
- **`remote_ip` is the visitor now.** It used to be the load balancer's address. It is now `httpx.ClientIP`, the same address the rate limits count.
- **gRPC lines carry `tenant`,** taken from the caller's `namespace` metadata.
- **Sampling follows the caller.**
  - The sampler is `ParentBased(TraceIDRatioBased(SampleRatio))`.
  - A call the caller sampled is sampled here too, so a trace is either complete or absent.
  - `SampleRatio` decides only for traces that start in this service.
- **OTLP can go to a hosted backend.**
  - An `https://host[/base]` endpoint is exported over TLS to `/base/v1/traces`.
  - `OTEL_EXPORTER_OTLP_HEADERS` (an API key) is honoured.
  - Before, every endpoint was plain HTTP and its path was dropped.
  - `host:port` and `http://...` work as before, for a collector in the cluster.
- **Background work is traced.** Each run of a `jobs` job and each tenant warmup pass gets its own request ID and root span. Their log lines carry them, and so do the gRPC calls they make.
- **HTTP spans are named after the matched route.**
  - The name is like "POST /query"; it used to be the middleware's own route.
  - Spans carry `request.id` and the status code.
  - A 5xx response marks the span failed.
- **Span error texts are masked** with `MaskPII`, like the logs.

### Added

- `observability.StartBackground(ctx, name, attrs...)`: a root span and a request ID for work no request started, such as a goroutine that outlives its request or a queue consumer.
- `observability.NewContextHandler`, `observability.ValidRequestID`, `observability.SpanAttrRequestID` and the `LogKey*` constants.
- `httpx.CORS` allows the `X-Request-ID` request header. The web client sends one with every API call, and shows its first eight characters as the error code of a technical failure.

### Fixed

- `FiberMiddleware` copies header values before they can outlive the request: fasthttp reuses its buffer for the next request on the connection. Gateways built with `httpx.FiberConfig()` were not affected, because it sets `Immutable`.

## v2.1.0 (2026-12-23)

### Behaviour changed

- **Logs mask personal data.** `observability.Init`, `InitLogger` and
  `appkit.Run` log through a handler that masks e-mail addresses and phone
  numbers in messages, string attributes and error texts
  (`o***@example.com`, `+*********67`). `appkit.Run` makes sure the default
  logger has it, so the standard `log` package goes through it as well; opt out
  with `appkit.RunWith(app, appkit.WithoutLogger())`. `observability.Config`
  has `KeepPII`, honoured only in development.
- **Text logs in development.** With an empty `Config.LogFormat` the logs are
  JSON in production and text when `ENVIRONMENT` is `development`, `dev`,
  `local` or `test`. `LOG_FORMAT=json|text` overrides both.
- **Streaming calls are refused unless guarded.** `NewGRPCServer` answers a
  streaming call with `Unimplemented` unless the server is built with
  `NewGRPCServerWithConfig` and a `ServiceAuth` (or its own stream
  interceptors). The gRPC health `Watch` and reflection streams stay open.
  Panics in stream handlers are now recovered. No platform service implements
  a streaming RPC today.
- **IPv6 clients are counted per /64.** `httpx.RateLimit` and the MCP
  key-guessing brake key IPv6 clients by their /64 network; IPv4 is unchanged.
  The buckets are still per pod: N replicas allow N times the budget.
- **Four more RPCs are never retried.** `ResolveCardReport`,
  `ResolveOwnerRequest`, `ValidateRoutePass` and `CheckDomain` have side
  effects despite their read-like names and are no longer repeated on
  `Unavailable`, like `VerifyPin`, `VerifyIdentity` and `ResolveDeepLink`
  before them. A method marked `idempotency_level = NO_SIDE_EFFECTS` or
  `IDEMPOTENT` in its proto is retried whatever its name (no platform proto
  carries the mark yet).
- **Tenant sync creates schemas only.** `SyncTenants` and `tenancy.Manager`
  create the tenant's schema and nothing else: no Postgres roles, no grants,
  the credentials are not decrypted, and roles made by older versions are left
  alone. The database user no longer needs `CREATEROLE`. `SyncTenants` returns
  an error naming every schema it could not create instead of only logging.
- **The tenant warmup no longer stops the process.** When `tenancy.Manager`
  cannot open its database during a warmup pass, it logs the error and tries
  again on the next pass; before, the library exited the process.
- GORM's SQL debug output (`enableLogs`) goes through `slog`
  (`component=gorm`) instead of a separate coloured stdout logger; the tenant
  packages log through `slog` with `service`, `app` and `namespace` fields.
- **Dependencies** (they raise the minimum for every service):
  - fasthttp v1.70.0 (fixes GO-2026-4950, path authorisation bypass). It
    answers malformed HTTP/1.1 requests with 400: no `Host` header, two `Host`
    headers, a bad request target. Tests that send an absolute URL through
    `fiber.App.Test` must send a path and set `req.Host` instead.
  - klauspost/compress v1.20.5 (GO-2026-6865), Fiber v2.52.16 (fixes in the
    CORS middleware, which the platform does not use), GORM v1.31.1 and
    gorm.io/driver/postgres v1.6.0 (the versions the services already run),
    cobra v1.10.2 (CLI only).

### Added

- `planlimits`: enforces the tariff caps a gateway forwards in the
  `plan-limits-bin` header (`Enforce`, `EnforceCount`, `EnforceAdding`), fails
  closed when a gRPC call carries no limits, with explicit marks for internal
  calls (`Internal`, `OutgoingInternal`, `InternalCallsInterceptor`) and a
  staged adoption (`ReportMissing`, `PLAN_LIMITS_MISSING=report`).
- `jobs`: `Every`, `Start`, `RunOnce` run periodic work at most once per
  interval across replicas, never concurrently, with the schedule kept in
  `public.gossiper_job_schedule` across restarts.
- Typed gRPC clients without the global registry or calls by method name:
  `NewClient`, `NewClientConn`, `ClientDialOptions` with `WithCallTimeout`,
  `WithRetryPolicy`, `WithUnaryInterceptors`, `WithoutRegisteredInterceptors`,
  `WithDialOptions`; `RetryPolicy`, `DefaultRetryPolicy`, `StrictRetryPolicy`,
  per-call `NoRetry()` and `RetryOnUnavailable()`; `DefaultCallTimeout` (10 s).
- `NewGRPCServerWithConfig(GRPCServerConfig{...})`, `NewServiceAuth` (one check
  for unary and stream calls), `NewServiceAuthStreamServerInterceptor`,
  `RecoveryStreamServerInterceptor`.
- `httpx.Readiness`, `RegisterHealthRoutesReady`, `MountHealthReady`:
  `/health/ready` reflects registered checks of local dependencies (200 with
  no checks, 503 when one fails).
- `httpx.AddressKey`, `ClientKey`, `ClientKeyFromRequest` for per-client
  buckets.
- `observability.NewLogHandler`, `NewMaskingHandler`, `MaskPII`,
  `LogFormatFor`, `IsDevelopment`; `appkit.RunE`, `RunWith`, `WithoutLogger`,
  `SetupLogger`.
- `OpenDB` (returns an error where `NewDB` exits), `EnsureTenantSchema`.
- `mcpkit/oauth`: `Server.UsedCodes` takes a shared `CodeStore` so a code is
  spent once across replicas; `ExchangeContext`.
- Every binary that imports the library or `appkit` embeds the time zone
  database (`time/tzdata`), so `time.LoadLocation` works in images without
  `/usr/share/zoneinfo`.

### Deprecated

- `Transport.Send` (a call by method name, checked at run time): use the
  generated typed clients through `NewClient`.
- `NewTenantManager`: use `EnsureTenantSchema` or `tenancy.Manager`.
- `EncryptedTenant.Credentials` and `tenancy.ManagerConfig.AppBundleSecret`:
  ignored.
- `NewDB` (exits the process on an error): use `OpenDB`. It goes away once the
  services have moved (audit P-01).
