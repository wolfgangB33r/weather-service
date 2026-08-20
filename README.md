# Weather Service

A clean weather dashboard built with Go and styled in the **Dynatrace Strato** design language. The Go server fetches live weather data from the [Open-Meteo](https://open-meteo.com) API and renders a server-side HTML page with SVG charts and a 24-hour hourly table.

![Weather Service dashboard showing Berlin weather with current conditions cards and 24-hour forecast charts](docs/screenshot.png)

---

## Features

- **Live weather data** — current temperature and wind speed for Berlin (52.52°N, 13.41°E)
- **24-hour forecast** — starting from the current hour, rendered as SVG line charts
- **Strato design** — dark-theme UI following Dynatrace's design language (colour tokens, card layouts, typography)
- **No JavaScript required** — all charts are SVG computed server-side; the page auto-refreshes via `<meta http-equiv="refresh">`
- **JSON API** — raw Open-Meteo data exposed at `/api/weather` for programmatic access
- **Pure OTel observability** — traces, metrics, and logs exported via OTLP; fully configured through standard OTel environment variables

---

## Architecture

```
browser
  │  GET /           → HTML page (Strato-styled, SSR)
  │  GET /api/weather → JSON (raw Open-Meteo response)
  ▼
Go HTTP server  (main.go)
  │  fetchWeather()  → Open-Meteo REST API
  │  buildChart()    → SVG polyline/polygon coordinates
  │  serveIndex()    → html/template → templates/index.html
  └─ serveAPI()      → json.Encoder

OTel pipeline (otel.go)
  ├─ otelhttp middleware  → HTTP server spans + http.server.request.duration metric
  ├─ fetchWeather span    → weather.api.fetch span + weather.api.fetch.duration metric
  └─ otelLogWriter        → stdlib log output captured as OTel log records
                              │
                              ▼
                         OTLP collector  (gRPC default / HTTP configurable)
```

| File | Purpose |
|---|---|
| `main.go` | HTTP handlers, weather fetching, SVG chart computation, OTel wiring |
| `otel.go` | OTel provider setup, log bridge, OTLP exporter selection |
| `templates/index.html` | Go HTML template — Strato-styled UI |
| `go.mod` | Module definition |

---

## Getting Started

### Prerequisites

- Go 1.22 or newer

### Run

```bash
go run .
```

The server starts on **http://localhost:8080**.

### Build

```bash
go build -o weather-service .
./weather-service
```

---

## Observability

The service uses the **pure OpenTelemetry Go SDK** to export all three signals — traces, metrics, and logs — over OTLP. All configuration is done via standard OTel environment variables; no code changes are needed to point at a different collector.

### Signals

| Signal | What is captured |
|---|---|
| **Traces** | One server span per HTTP request (via `otelhttp` middleware); one child span per Open-Meteo upstream call (`weather.api.fetch`) with `weather.lat` / `weather.lon` / `http.response.status_code` attributes |
| **Metrics** | `http.server.request.duration` histogram (HTTP server — auto from `otelhttp`); `weather.api.fetch.duration` histogram (upstream API latency, labelled `error=true/false`) |
| **Logs** | Every line written to the Go stdlib `log` package is captured as a structured OTel log record (logger scope: `io.system`) with inferred severity (`INFO` / `WARN` / `ERROR` / `FATAL`). Output is also mirrored to stderr |

### Configuration

| Environment variable | Purpose | Example |
|---|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Collector base URL | `https://<env-id>.live.dynatrace.com/api/v2/otlp` |
| `OTEL_EXPORTER_OTLP_HEADERS` | Auth headers (comma-separated `key=value`) | `Authorization=Api-Token dt0c01.xxx` |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | Transport protocol — `grpc` (default) or `http/protobuf` | `http/protobuf` |
| `OTEL_SERVICE_NAME` | `service.name` resource attribute | `weather-service` |
| `OTEL_RESOURCE_ATTRIBUTES` | Additional resource attributes | `deployment.environment=production` |

Per-signal overrides follow the OTel specification (`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`, etc.).

### Example — Dynatrace

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT="https://<your-env-id>.live.dynatrace.com/api/v2/otlp"
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Api-Token <dt0c01.token>"
export OTEL_EXPORTER_OTLP_PROTOCOL="http/protobuf"
export OTEL_SERVICE_NAME="weather-service"
export OTEL_RESOURCE_ATTRIBUTES="deployment.environment=production"
go run .
```

### Example — local OpenTelemetry Collector (gRPC, no auth)

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT="http://localhost:4317"
# OTEL_EXPORTER_OTLP_PROTOCOL defaults to grpc
go run .
```

If `OTEL_EXPORTER_OTLP_ENDPOINT` is not set the exporters default to `localhost:4317` (gRPC) or `localhost:4318` (HTTP). The service starts and serves traffic regardless — telemetry is best-effort and won't block the HTTP server.

---

## Endpoints

| Endpoint | Method | Description |
|---|---|---|
| `/` | GET | Strato-styled weather dashboard (HTML) |
| `/api/weather` | GET | Raw Open-Meteo JSON response |

### Example API response

```json
{
  "current": {
    "time": "2026-08-20T08:00",
    "temperature_2m": 16.9,
    "wind_speed_10m": 9.4
  },
  "hourly": {
    "time": ["2026-08-20T00:00", "2026-08-20T01:00", ...],
    "temperature_2m": [14.2, 13.8, ...],
    "relative_humidity_2m": [72, 74, ...],
    "wind_speed_10m": [6.1, 5.8, ...]
  }
}
```

---

## UI Overview

The dashboard page contains three sections:

### 1. Current Conditions
Three metric cards showing:
- **Temperature** — at 2 m above ground (°C)
- **Wind Speed** — at 10 m above ground (km/h)
- **Observation Time** — UTC timestamp of the latest reading

### 2. 24-Hour Forecast Charts
Two SVG line charts (server-side rendered) covering the next 24 hours from the current time:
- **Temperature chart** — amber line with gradient fill
- **Wind Speed chart** — teal/cyan line with gradient fill

Both charts include Y-axis value labels and X-axis hourly time labels.

### 3. Hourly Data Table
A tabular view of all 24 forecast entries:

| Time | Temperature | Rel. Humidity | Wind Speed |
|---|---|---|---|
| 09:00 | 17.1 °C | 68 % | 9.4 km/h |
| 10:00 | 18.1 °C | 63 % | 8.1 km/h |
| … | … | … | … |

---

## Design

The UI follows the **Dynatrace Strato** design language:

| Token | Value | Usage |
|---|---|---|
| Background | `#14141f` | Page background |
| Surface | `#1e1e2e` | Cards, header |
| Accent (blue) | `#1496ff` | Dynatrace brand, clock card |
| Temperature | `#f5ac37` | Temperature chart & values |
| Wind | `#57c6e1` | Wind chart & values |
| Humidity | `#6bcb77` | Humidity values, live dot |
| Error | `#f75656` | Error state |
| Text muted | `rgba(255,255,255,0.55)` | Secondary labels |

The page uses system fonts (`-apple-system`, `BlinkMacSystemFont`, `Segoe UI`) to match Strato's clean typography without requiring external font loading.

---

## Data Source

Weather data is fetched from the [Open-Meteo API](https://open-meteo.com) — free, no API key required.

**API URL used:**
```
https://api.open-meteo.com/v1/forecast
  ?latitude=52.52
  &longitude=13.41
  &current=temperature_2m,wind_speed_10m
  &hourly=temperature_2m,relative_humidity_2m,wind_speed_10m
```

The API returns 7 days of hourly data (168 entries). The server selects the 24-hour window starting from the current UTC hour.
