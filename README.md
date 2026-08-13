# checkout-service — a Bindplane demo workload

A small Go storefront API that emits **logs, metrics and traces continuously**, in
several deliberately different shapes, so there is something real to point a
[Bindplane](https://bindplane.com) pipeline at.

The interesting part is not the app. It is that the app produces exactly the
messy telemetry Bindplane exists to clean up — unparsed text logs, PII in log
bodies, multi-line stack traces, a flood of low-value DEBUG, and metrics whose
cardinality you can blow up on command — and every one of those knobs is
adjustable at runtime over HTTP while the pipeline is running.

- [What it emits](#what-it-emits)
- [Running locally](#running-locally)
- [Instrumenting with BDOT](#instrumenting-with-bdot)
- [Driving the demo](#driving-the-demo)
- [Troubleshooting](#troubleshooting)

## What it emits

| Signal | How it leaves the process | What it exercises in Bindplane |
|---|---|---|
| Logs (OTLP) | `otlploggrpc` → collector `:4317` | OTLP source; structured records, trace-correlated |
| Logs (JSON file) | `<LOG_DIR>/app.json` | File source + JSON parsing |
| Logs (text file) | `<LOG_DIR>/access.log` | File source + **regex / Apache parsing** |
| Logs (raw text) | `<LOG_DIR>/runtime.log` | File source + **multiline / recombine** |
| Logs (stdout) | container stdout, JSON | Container / journald source |
| Metrics | `otlpmetricgrpc`, every 10s | Order counters, value + latency histograms, inventory, Go runtime |
| Traces | `otlptracegrpc` | `orders.create` → validate → inventory → payment → persist |

Every structured log carries `trace_id` / `span_id`, so log↔trace correlation
works in whatever backend you route to.

## Running locally

**Docker** with Compose v2 is the only prerequisite — the Go toolchain lives
inside the build image, so you never need it installed.

Put your install secret key in `.env` (see
[Instrumenting with BDOT](#instrumenting-with-bdot)), then bring up the app, a
load generator, and a BDOT collector that Bindplane configures for you:

```bash
cp .env.example .env     # paste OPAMP_SECRET_KEY
make up                  # docker compose up --build -d
make logs                # tail the collector
```

```mermaid
flowchart LR
    you["you<br/>curl /admin/chaos"]
    lg["checkout-loadgen<br/>~5 rps, bursts"]

    subgraph compose["docker compose"]
        direction TB
        app["checkout-service<br/>Go + OTel SDK · :8080"]
        vol[("applogs volume<br/>app.json · access.log<br/>runtime.log")]
        col["bdot-collector<br/>OTLP :4317 / :4318"]
        app -->|"OTLP gRPC<br/>logs · metrics · traces"| col
        app -->|"writes"| vol
        vol -->|"ro mount<br/>/var/log/checkout"| col
    end

    cloud["Bindplane Cloud<br/>app.bindplane.com"]
    dest[("your destination")]

    you --> app
    lg -->|"HTTP :8080"| app
    col <-.->|"OpAMP wss<br/>pipeline config"| cloud
    col -->|"per the config<br/>you built"| dest

    classDef ext fill:#f5f5f5,stroke:#999,color:#111,stroke-dasharray:4 3
    class cloud,dest ext
```

Solid arrows are telemetry. The dashed one is OpAMP: the collector ships with
no pipeline of its own and receives its entire configuration from Bindplane,
which is why nothing downstream is pinned in this repo.

Confirm it works:

```bash
curl -s localhost:8080/healthz
curl -sX POST localhost:8080/api/orders -d '{"sku":"SKU-1002","quantity":2}'

# the collector's own logs; agent should also show Connected in the UI
docker logs bdot-collector | tail -20
```

Tear down (including the log volume):

```bash
make down
```

The three services:

| Container | What it does |
|---|---|
| `checkout-service` | The API, on `localhost:8080`. Writes log files to the shared `applogs` volume. |
| `checkout-loadgen` | ~5 rps of mixed traffic, tripling for 20s every 2 minutes so throughput graphs have shape. |
| `bdot-collector` | BDOT collector. OTLP on `4317`/`4318`, health on `13133`, zPages on `55679`. Mounts `applogs` read-only at `/var/log/checkout`. |

### Make targets

Every target is Docker-only; `make help` prints this list.

| Target | What it does |
|---|---|
| `up` | App + loadgen + a collector managed by Bindplane Cloud (needs `.env`) |
| `logs` | Tail the collector |
| `down` | Stop everything and remove volumes |
| `chaos`, `chaos-*` | Show or change the live telemetry dials |

### Configuration

All environment variables, all optional. `docker-compose.yaml` already sets
the ones that differ inside the containers (`LOG_DIR=/var/log/checkout`,
`OTEL_EXPORTER_OTLP_ENDPOINT=collector:4317`); the defaults below are what the
binary uses on its own.

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | HTTP listen port |
| `OTEL_SERVICE_NAME` | `checkout-service` | `service.name` resource attribute |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `localhost:4317` | Collector OTLP **gRPC** endpoint, `host:port` (no scheme) |
| `OTEL_EXPORTER_OTLP_INSECURE` | `true` | `false` to require TLS |
| `SERVICE_VERSION` | `1.4.2` | `service.version` |
| `DEPLOYMENT_ENV` | `demo` | `deployment.environment.name` |
| `LOG_DIR` | `./logs` | Where the three log files go; empty disables file logging |
| `LOG_LEVEL` | `debug` | `debug` / `info` / `warn` / `error` |
| `LOG_STDOUT` | `true` | JSON logs to stdout as well |
| `ERROR_RATE`, `PII_RATE`, `PANIC_RATE`, `NOISE_LOGS`, `EXTRA_LATENCY_MS`, `HIGH_CARDINALITY` | see below | Starting values for the chaos dials |

### Endpoints

```
GET  /healthz
GET  /api/products
POST /api/orders            {"sku":"SKU-1002","quantity":2}
GET  /api/orders/{id}
GET  /admin/chaos
POST /admin/chaos
```

## Instrumenting with BDOT

**BDOT** is the Bindplane Distribution for OpenTelemetry — an OTel Collector
with extra receivers/processors plus an OpAMP client, so Bindplane can manage
its configuration remotely. This repo runs it in **managed mode only**: the
collector ships with no pipeline of its own and gets everything from
[app.bindplane.com](https://app.bindplane.com) over a websocket. Nothing else
to stand up, and no YAML in this repo to drift out of sync with the UI.

**a. Get an install secret key.** In the UI: **Agents → Install Agent**. Choose
any platform; the command it prints contains the secret key. Copy just the key.

**b. Point the collector at it:**

```bash
cp .env.example .env
```

```bash
# .env
OPAMP_ENDPOINT=wss://app.bindplane.com/v1/opamp
OPAMP_SECRET_KEY=<paste it here>
OPAMP_LABELS=app=checkout,env=demo,ephemeral=true
```

The endpoint is already the default in `docker-compose.yaml`, so in practice
the secret key is the only value you have to fill in.

**c. Start the stack:**

```bash
make up
```

The collector should appear in **Agents** within a few seconds, labelled
`app=checkout, env=demo`. If it does not, check `docker logs bdot-collector`
for `Starting In Managed Mode` followed by a connection error.

The four environment variables that matter, all set in `docker-compose.yaml`:

| Variable | Purpose |
|---|---|
| `OPAMP_ENDPOINT` | Bindplane Cloud OpAMP websocket URL |
| `OPAMP_SECRET_KEY` | Enrolls the agent |
| `OPAMP_LABELS` | Comma-separated labels; this is how configurations get targeted at fleets |
| `MANAGER_YAML_PATH` | Where the agent persists its identity across restarts. Leaving it unset drops the collector into standalone mode, which this setup never wants |

**d. Build the configuration.** In the UI, **Configurations → New**, platform
Linux, then add:

*Sources*

1. **OTLP** — gRPC `0.0.0.0:4317`, HTTP `0.0.0.0:4318`. Picks up logs, metrics
   and traces from the Go SDK in one shot.
2. **File** — path `/var/log/checkout/app.json`. Add a **Parse JSON** processor
   on the source, parse from `body`, map severity from the `level` field.
3. **File** — path `/var/log/checkout/access.log`. Add **Parse with Regex**;
   this is the one to do live, because the preview pane shows extracted fields
   before you deploy anything:
   ```
   ^(?P<client_ip>\S+) \S+ (?P<user>\S+) \[(?P<ts>[^\]]+)\] "(?P<method>\S+) (?P<path>\S+) (?P<proto>[^"]+)" (?P<status>\d{3}) (?P<bytes>\d+) "(?P<referer>[^"]*)" "(?P<user_agent>[^"]*)" (?P<duration_s>[\d.]+)$
   ```
4. **File** — path `/var/log/checkout/runtime.log`, with multiline enabled and
   line start pattern `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}`. Without this,
   each panic arrives as a dozen orphaned single-line records.

*Processors worth adding, in this order*

| Processor | Why, and how to make it visible |
|---|---|
| **Mask Sensitive Data** | Run `make chaos-pii` first so every request leaks a card number, SSN and bearer token. Add the processor, redeploy, show them gone downstream while the raw file on disk is untouched. |
| **Filter by Severity / Sampling** | Run `make chaos-noise` for a ~20× volume spike, then drop DEBUG and watch the throughput graph fall. This is the cost conversation. |
| **Delete Attribute / Aggregate Metrics** | Run `make chaos-cardinality` to attach `customer.id` to every metric, then strip it back off. |
| **Add Fields** | Stamp `team`, `cost_center` — the governance angle. |

*Destinations* — Bindplane's own **Dev Null** or a **File** destination is
enough to demo the mechanics; add a second destination and route by severity
to show fan-out.

**e. Roll it out.** Attach the configuration to the agent and deploy.

To show fleet management, run more than one collector and push a single config
change to all of them by label. Compose refuses to scale a service that has a
fixed `container_name`, so comment out `container_name: bdot-collector` in
`docker-compose.yaml` first, then:

```bash
docker compose up -d --scale collector=3
```

Three agents enroll with the same `app=checkout` labels; change the
configuration once and watch all three roll. That is the part a hand-written
YAML file on a box cannot do.

## Driving the demo

`POST /admin/chaos` takes a **partial** body, so each call changes only the
dials you name. Change the shape of the data mid-conversation, then show the
processor absorbing it.

```bash
make chaos               # show current dials
make chaos-noise         # 60 DEBUG lines per request  → filter / sample / reduce
make chaos-pii           # PII on every request        → mask sensitive data
make chaos-errors        # 50% failures + stack traces → multiline, severity routing
make chaos-slow          # +1.5s per payment           → latency histogram moves
make chaos-cardinality   # customer_id on metrics      → delete attribute / aggregate
make chaos-reset
```

```bash
curl -sX POST localhost:8080/admin/chaos -d '{"noise_logs_per_request":60}'
```

| Dial | Meaning |
|---|---|
| `error_rate` | Fraction of orders that fail (declines, timeouts, 429s, DB resets) |
| `panic_rate` | Fraction that dump a multi-line Go stack trace |
| `noise_logs_per_request` | Extra DEBUG lines per request |
| `pii_rate` | Fraction logging card numbers, SSNs, emails, bearer tokens |
| `extra_latency_ms` | Added to every payment call |
| `high_cardinality` | Adds `customer.id` to metric attributes |

### A narrative that works

1. **Start clean.** `make up`, show the agent enrolling and all three signals arriving.
2. **Parse.** Add the `access.log` source and build the regex live in the
   preview pane.
3. **Mask.** `make chaos-pii`, show the leak, add the processor, show it gone —
   without redeploying the app.
4. **Reduce.** `make chaos-noise`, then filter. Talk about the bill.
5. **Route.** Errors to one destination, everything else to cheap archive.
6. **Fleet.** Scale to three collectors, roll a change out by label.

## Troubleshooting

| Symptom | Cause |
|---|---|
| `required variable OPAMP_SECRET_KEY is missing` | No `.env`, or the key is blank. `cp .env.example .env` and paste the key from **Agents → Install Agent**. |
| Collector logs `Starting In Managed Mode` then `unsupported URL` | `OPAMP_ENDPOINT` is empty or malformed. It must be a full `wss://.../v1/opamp` URL. |
| `open /out/...: permission denied` | The collector runs as user `otel`; it cannot write to a root-owned bind mount. Write inside `/etc/otel/storage`. |
| Access-log records never reach the destination | A severity filter is dropping them. Parsed access logs have **no** severity, so a rule like `severity_number < SEVERITY_NUMBER_INFO` matches `UNSPECIFIED` (0) and silently eats every one. Scope the filter to the other sources, or guard with `severity_number != SEVERITY_NUMBER_UNSPECIFIED and ...`. |
| Changed the pipeline in Bindplane, nothing changed | The configuration has to be *rolled out* to the agent, not just saved. |
| No file logs at all | `LOG_DIR` unset or not writable. In Docker both containers must share the `applogs` volume. |
| Code change not taking effect | `make up` passes `--build`, but a bare `docker compose up -d` does not rebuild the image. |

## Layout

```
cmd/server          the service
cmd/loadgen         traffic generator (bursts every 2 minutes)
internal/telemetry  OTel SDK setup: resource + logs/metrics/traces exporters
internal/applog     slog fan-out: stdout, JSON file, access log, raw text, OTLP
internal/scenario   chaos dials + fake customers, products, failures, panics
internal/api        HTTP handlers, spans, metric instruments
```

## Notes

- Log files are never rotated. For a long-running demo, cap them or add
  `logrotate` — or leave it and use it as an excuse to talk about how the
  collector handles file rotation.
- Card numbers, SSNs and tokens are randomly generated fakes.
- The collector image is pinned to `bindplane-agent:1.84.0`. Bump it if
  Bindplane Cloud has moved on by the time you demo — a stale agent version
  shows up as a warning on the Agents page.
