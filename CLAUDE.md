# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

A Go demo workload for exploring [Bindplane](https://bindplane.com), built for an
interview. It is a fake storefront API whose real product is the *telemetry it
emits*: logs, metrics and traces in several deliberately awkward shapes (raw
text, PII in bodies, multi-line panics, DEBUG floods, high-cardinality metrics)
so a Bindplane pipeline has something to parse, mask, filter and route.

When changing this code, ask "does this make the telemetry more interesting to
process?" — not "is this a well-factored storefront?". The failure modes,
noise and PII are features.

## Commands

The Makefile is Docker-only by design — the Go toolchain lives in the build
image, and the README tells users Docker is the sole prerequisite. Do not add
`go build` / `go run` targets back.

```bash
make up           # app + loadgen + collector managed by Bindplane Cloud (needs .env)
make logs         # tail the collector
make down         # stop everything, remove volumes
make chaos-*      # reshape the live telemetry (see README)
```

`make up` is the only way to run the stack — there is no local-config mode and
no non-Docker path. It requires `OPAMP_SECRET_KEY` in `.env`; compose fails
fast with a message if it is missing.

There are **no tests**, and no make target compiles Go on the host. `make up`
rebuilds the image, so a compile error surfaces there — but for a fast check
while editing, run the toolchain directly:

```bash
export PATH=$HOME/.local/go/bin:$PATH   # Go 1.26.5, user-local, set by ~/.bashrc
go vet ./... && go build ./...
```

Note the Dockerfile pins `golang:1.25-alpine` and `go.mod` declares `go 1.24.0`,
both below the local toolchain. Keep new code within those bounds or bump all
three together.

Then verify behaviour by running the stack. What the collector does with the
data is configured in Bindplane, so there is no local exporter output to read —
check the agent's own logs and the UI:

```bash
docker logs bdot-collector | tail -20
docker exec checkout-service tail -3 /var/log/checkout/app.json
```

## Architecture

Four packages under `internal/`, wired together in `cmd/server/main.go`:

- **`telemetry`** — OTel SDK setup. Builds one `resource.Resource` and three
  OTLP/gRPC pipelines (logs, metrics, traces) plus Go runtime metrics. Returns
  a `Providers` with a single `Shutdown` that flushes all of them in reverse.
- **`applog`** — the log fan-out. `Setup` returns a `Pipeline` holding three
  distinct sinks that the rest of the app writes to independently.
- **`scenario`** — `Knobs` (the live-tunable chaos dials, mutex-guarded) plus
  every fake-data generator: customers with PII, catalog, failure modes, noise
  messages, stack traces.
- **`api`** — HTTP handlers, spans, metric instruments. `api.New` takes the
  logger, access log and raw log explicitly, so adding a sink means changing
  that signature.

### The four log surfaces

This is the part that requires reading multiple files. Each surface exists to
exercise a *different* Bindplane source, so they are not interchangeable:

| Surface | Written by | Exercises |
|---|---|---|
| stdout + `app.json` | `slog` via the fan-out handler | JSON parsing |
| OTLP | `otelslog` bridge, same fan-out | OTLP source, native trace context |
| `access.log` | `applog.AccessLog`, Apache-combined text | regex parsing, masking in text |
| `runtime.log` | `applog.RawLog`, genuine multi-line text | multiline / recombine, masking after recombine |

PII deliberately reaches all four, not just the structured ones. The access
log's combined-format *user* field carries the shopper's email whenever the PII
gate fires: middleware cannot know who the shopper is, so `withAccessLog` puts a
mutable `accessInfo` box in the request context and the handler calls
`setAccessUser`. It stays `-` when `pii_rate` is 0.

The slog handler chain is `fanoutHandler → [traceContextHandler → stdout JSON,
traceContextHandler → app.json JSON, otelslog bridge]`. `traceContextHandler`
wraps the flat sinks *individually* rather than the whole fan-out, because the
OTLP bridge carries trace context natively and would otherwise get
`trace_id`/`span_id` stamped on a second time as plain attributes. Keep it that
way if you add a sink: wrap it only if it is flat.

`fanoutHandler.Handle` must pass `r.Clone()` to each child — `slog.Record` is
not safe to hand to multiple consumers — and it attempts every sink, joining
errors, so one failing file cannot take the other three surfaces down with it.

Stack traces intentionally go to **both** `runtime.log` (as raw multi-line
text) and the structured logger (as one record with a `stack_trace` attribute),
so the multiline demo and trace correlation both work. When the PII gate fires
for that request, the dump also carries a `request context:` line of card
numbers and tokens — masking then has to run *after* multiline recombination,
which is the point.

### Coupling to the pipeline built in Bindplane

The parsing lives in Bindplane, not in this repo — there is no collector YAML
here to grep. That makes the coupling invisible and easy to break: change a log
format and the pipeline keeps running while records silently stop matching.

- `AccessLog.Write`'s format string ↔ the Apache/regex parser on `access.log`
- `RawLog.Write`'s RFC3339 prefix ↔ the multiline `line_start_pattern` on `runtime.log`
  (nothing else the panic dump emits may start with a timestamp, or it splits)
- slog's `time` / `level` / `msg` keys ↔ the JSON parser and severity mapping on `app.json`

The README's "Building the pipeline" section is the only written record of those
expectations. **Update it in the same change as any log-format edit**, otherwise
the next person configures a pipeline against a format that no longer exists.

### Chaos knobs

`POST /admin/chaos` decodes into a **copy of the current `Values`**, which is
what makes partial updates work (`{"pii_rate":1.0}` leaves the rest alone).
`scenario.Chance(p)` is the single probability gate used throughout. Panic
probability is normalised against error rate (`panicRate / max(errorRate, ε)`)
because panics only fire inside the failure branch.

## Traps hit while building this

- **semconv version must match the SDK.** `resource.Merge` fails with
  "conflicting Schema URL" if `semconv/vX` differs from what `resource.Default()`
  uses. Currently `semconv/v1.37.0` with SDK v1.38.0.
- **`MANAGER_YAML_PATH` must stay set.** Clearing it drops the collector out of
  managed mode and it then dies looking for a local config file. Symptom:
  `Starting Standalone Mode` in the collector logs.
- **`OPAMP_SECRET_KEY` is intentionally a hard-required compose variable**
  (`${VAR:?...}`). It can be strict because there is no override file that
  could satisfy it later — compose interpolates *before* merging overrides, so
  a `:?` in a base file fires even when an override would have provided the
  value. Remember that if an override file is ever reintroduced.
- **The collector runs as user `otel`** and cannot write to root-owned bind
  mounts. If you add a file exporter, write inside `/etc/otel/storage`.
- **A severity filter silently eats access logs.** Parsed access-log records
  have no severity, so `severity_number < SEVERITY_NUMBER_INFO` matches
  `UNSPECIFIED` (0). Always guard with
  `severity_number != SEVERITY_NUMBER_UNSPECIFIED and ...`.
- **The app writes log files as root** into the shared `applogs` volume; the
  collector mounts it read-only. Files are 0644 and the directory 0755, which
  is the only reason the `otel` user can read them.
