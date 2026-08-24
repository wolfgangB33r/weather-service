package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
)

const (
	apiURLFmt   = "https://api.open-meteo.com/v1/forecast?latitude=%.6f&longitude=%.6f&current=temperature_2m,wind_speed_10m,weathercode&hourly=temperature_2m,relative_humidity_2m,wind_speed_10m,weathercode,precipitation_probability"
	listenAddr  = ":8080"
	defaultCity = "Berlin"
	defaultLat  = 52.52
	defaultLon  = 13.41
)

// SVG chart layout constants (viewport: 900×180)
const (
	svgW  = 900.0
	svgH  = 180.0
	padL  = 52.0
	padR  = 16.0
	padT  = 12.0
	padB  = 30.0
	plotW = svgW - padL - padR
	plotH = svgH - padT - padB
)

// ── Domain types ─────────────────────────────────────────────

type WeatherResponse struct {
	Current WeatherCurrent `json:"current"`
	Hourly  WeatherHourly  `json:"hourly"`
}

type WeatherCurrent struct {
	Time          string  `json:"time"`
	Temperature2m float64 `json:"temperature_2m"`
	WindSpeed10m  float64 `json:"wind_speed_10m"`
	Weathercode   int     `json:"weathercode"`
}

type WeatherHourly struct {
	Time                     []string  `json:"time"`
	Temperature2m            []float64 `json:"temperature_2m"`
	RelativeHumidity2m       []int     `json:"relative_humidity_2m"`
	WindSpeed10m             []float64 `json:"wind_speed_10m"`
	Weathercode              []int     `json:"weathercode"`
	PrecipitationProbability []int     `json:"precipitation_probability"`
}

type HourlyEntry struct {
	Time                     string
	Temperature2m            float64
	RelativeHumidity2m       int
	WindSpeed10m             float64
	Weathercode              int
	PrecipitationProbability int
}

type Label struct {
	X, Y  float64
	Value string
}

type Chart struct {
	LinePoints string
	FillPoints string
	YLabels    []Label
	XLabels    []Label
}

type RainBar struct {
	X, Y, W, H float64
	Value       int
	HighRisk    bool
}

type BarChart struct {
	Bars    []RainBar
	YLabels []Label
	XLabels []Label
}

type Condition struct {
	Label string
	Icon  string // sunny | partly-cloudy | cloudy | foggy | drizzle | rainy | snowy | stormy
}

type PageData struct {
	CityName    string
	Lat, Lon    float64
	Coords      string
	Current     WeatherCurrent
	HourlyData  []HourlyEntry
	CurrentTime string
	Error       string
	TempChart   Chart
	WindChart   Chart
	RainChart   BarChart
	Condition   Condition
	MaxRainProb int
}

// fetchDuration records Open-Meteo API call latency; initialized in main after OTel setup.
var fetchDuration metric.Float64Histogram

// ── Weather fetching ──────────────────────────────────────────

func fetchWeather(ctx context.Context, lat, lon float64) (*WeatherResponse, error) {
	ctx, span := otel.Tracer("weather-service").Start(ctx, "weather.api.fetch",
		// trace.WithSpanKind(trace.SpanKindClient), // implied by otelhttp transport
	)
	span.SetAttributes(
		attribute.Float64("weather.lat", lat),
		attribute.Float64("weather.lon", lon),
	)
	defer span.End()

	start := time.Now()
	errored := false

	recordDur := func() {
		if fetchDuration != nil {
			fetchDuration.Record(ctx, time.Since(start).Seconds(),
				metric.WithAttributes(attribute.Bool("error", errored)),
			)
		}
	}

	url := fmt.Sprintf(apiURLFmt, lat, lon)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		errored = true
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		recordDur()
		return nil, err
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		errored = true
		log.Printf("error: open-meteo request failed: lat=%.4f lon=%.4f error=%v", lat, lon, err)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		recordDur()
		return nil, err
	}
	defer resp.Body.Close()

	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := fmt.Errorf("upstream status %d", resp.StatusCode)
		log.Printf("error: open-meteo API error: status=%d lat=%.4f lon=%.4f", resp.StatusCode, lat, lon)
		errored = true
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		recordDur()
		return nil, err
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		errored = true
		log.Printf("error: reading open-meteo response body: lat=%.4f lon=%.4f error=%v", lat, lon, err)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		recordDur()
		return nil, err
	}

	var w WeatherResponse
	if err := json.Unmarshal(body, &w); err != nil {
		errored = true
		log.Printf("error: parsing open-meteo response: lat=%.4f lon=%.4f error=%v", lat, lon, err)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		recordDur()
		return nil, err
	}

	recordDur()
	return &w, nil
}

// ── Helpers ───────────────────────────────────────────────────

func coordStr(lat, lon float64) string {
	la, ld := lat, "N"
	if lat < 0 {
		la, ld = -lat, "S"
	}
	lo, lod := lon, "E"
	if lon < 0 {
		lo, lod = -lon, "W"
	}
	return fmt.Sprintf("%.2f°%s  %.2f°%s", la, ld, lo, lod)
}

func parseLocation(r *http.Request) (city string, lat, lon float64) {
	city, lat, lon = defaultCity, defaultLat, defaultLon
	q := r.URL.Query()
	if v := q.Get("city"); v != "" && len(v) <= 100 {
		city = v
	}
	if v := q.Get("lat"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err != nil {
			log.Printf("warn: invalid lat param %q: %v — using default", v, err)
		} else if f < -90 || f > 90 {
			log.Printf("warn: lat param out of range: %.4f — using default", f)
		} else {
			lat = f
		}
	}
	if v := q.Get("lon"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err != nil {
			log.Printf("warn: invalid lon param %q: %v — using default", v, err)
		} else if f < -180 || f > 180 {
			log.Printf("warn: lon param out of range: %.4f — using default", f)
		} else {
			lon = f
		}
	}
	return
}

func minMax(vals []float64) (float64, float64) {
	mn, mx := vals[0], vals[0]
	for _, v := range vals[1:] {
		if v < mn {
			mn = v
		}
		if v > mx {
			mx = v
		}
	}
	pad := (mx - mn) * 0.15
	if pad < 1 {
		pad = 1
	}
	return mn - pad, mx + pad
}

func buildChart(vals []float64, times []string) Chart {
	if len(vals) < 2 {
		return Chart{}
	}
	n := len(vals)
	mn, mx := minMax(vals)
	rng := mx - mn

	pts := make([]string, n)
	for i, v := range vals {
		x := padL + float64(i)/float64(n-1)*plotW
		y := padT + (1-(v-mn)/rng)*plotH
		pts[i] = fmt.Sprintf("%.1f,%.1f", x, y)
	}
	line := strings.Join(pts, " ")
	fill := fmt.Sprintf("%s %.1f,%.1f %.1f,%.1f", line, padL+plotW, padT+plotH, padL, padT+plotH)

	var yLabels []Label
	for i := 0; i <= 4; i++ {
		frac := float64(i) / 4
		y := padT + (1-frac)*plotH
		yLabels = append(yLabels, Label{X: padL - 6, Y: y, Value: fmt.Sprintf("%.0f", mn+frac*rng)})
	}

	var xLabels []Label
	for i := 0; i < n; i += 6 {
		x := padL + float64(i)/float64(n-1)*plotW
		t := times[i]
		if len(t) >= 16 {
			t = t[11:16]
		}
		xLabels = append(xLabels, Label{X: x, Y: padT + plotH + 20, Value: t})
	}

	return Chart{LinePoints: line, FillPoints: fill, YLabels: yLabels, XLabels: xLabels}
}

func wmoCondition(code int) Condition {
	switch {
	case code == 0:
		return Condition{"Clear Sky", "sunny"}
	case code <= 2:
		return Condition{"Partly Cloudy", "partly-cloudy"}
	case code == 3:
		return Condition{"Overcast", "cloudy"}
	case code <= 48:
		return Condition{"Foggy", "foggy"}
	case code <= 55:
		return Condition{"Drizzle", "drizzle"}
	case code <= 65:
		return Condition{"Rain", "rainy"}
	case code <= 77:
		return Condition{"Snow", "snowy"}
	case code <= 82:
		return Condition{"Rain Showers", "rainy"}
	case code <= 94:
		return Condition{"Snow Showers", "snowy"}
	default:
		return Condition{"Thunderstorm", "stormy"}
	}
}

func buildRainChart(probs []int, times []string) BarChart {
	n := len(probs)
	if n == 0 {
		return BarChart{}
	}
	step := plotW / float64(n)
	barW := step * 0.72

	bars := make([]RainBar, n)
	for i, p := range probs {
		x := padL + float64(i)*step + (step-barW)/2
		h := float64(p) / 100.0 * plotH
		if h < 0 {
			h = 0
		}
		bars[i] = RainBar{X: x, Y: padT + plotH - h, W: barW, H: h, Value: p, HighRisk: p >= 50}
	}

	yLabels := []Label{
		{X: padL - 6, Y: padT + plotH, Value: "0%"},
		{X: padL - 6, Y: padT + plotH*0.5, Value: "50%"},
		{X: padL - 6, Y: padT, Value: "100%"},
	}

	var xLabels []Label
	for i := 0; i < n; i += 6 {
		x := padL + (float64(i)+0.5)*step
		t := times[i]
		if len(t) >= 16 {
			t = t[11:16]
		}
		xLabels = append(xLabels, Label{X: x, Y: padT + plotH + 20, Value: t})
	}

	return BarChart{Bars: bars, YLabels: yLabels, XLabels: xLabels}
}

// ── Template ──────────────────────────────────────────────────

var page *template.Template

func init() {
	fns := template.FuncMap{
		"fmtTime": func(s string) string {
			t, err := time.Parse("2006-01-02T15:04", s)
			if err != nil {
				return s
			}
			return t.Format("Jan 2, 2006 · 15:04")
		},
		"fmtHour": func(s string) string {
			if len(s) >= 16 {
				return s[11:16]
			}
			return s
		},
		"wmoLabel": func(code int) string {
			return wmoCondition(code).Label
		},
	}
	page = template.Must(template.New("index.html").Funcs(fns).ParseFiles("templates/index.html"))
}

// ── HTTP handlers ─────────────────────────────────────────────

func serveIndex(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	city, lat, lon := parseLocation(r)

	data := PageData{
		CityName:    city,
		Lat:         lat,
		Lon:         lon,
		Coords:      coordStr(lat, lon),
		CurrentTime: time.Now().UTC().Format("Mon, 02 Jan 2006 · 15:04 UTC"),
	}

	
	if city == "Cairo" {
		log.Println("Cairo selected")
		log.Printf("error: weather fetch failed for %q (%.4f, %.4f): %v", city, lat, lon, "simulated error")
		lat, lon = 999.0, 999.0
	}

	weather, err := fetchWeather(ctx, lat, lon)
	if err != nil {
		log.Printf("error: weather fetch failed for %q (%.4f, %.4f): %v", city, lat, lon, err)
		data.Error = err.Error()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = page.Execute(w, data)
		return
	}

	data.Current = weather.Current

	h := weather.Hourly
	now := time.Now().UTC()
	start := 0
	for i, ts := range h.Time {
		if t, err := time.Parse("2006-01-02T15:04", ts); err == nil && !t.Before(now) {
			start = i
			break
		}
	}
	end := start + 24
	if end > len(h.Time) {
		end = len(h.Time)
	}

	count := end - start
	entries := make([]HourlyEntry, count)
	temps := make([]float64, count)
	winds := make([]float64, count)
	rainProbs := make([]int, count)
	maxRainProb := 0

	for i := 0; i < count; i++ {
		idx := start + i
		hum := 0
		if idx < len(h.RelativeHumidity2m) {
			hum = h.RelativeHumidity2m[idx]
		}
		prob := 0
		if idx < len(h.PrecipitationProbability) {
			prob = h.PrecipitationProbability[idx]
		}
		wc := 0
		if idx < len(h.Weathercode) {
			wc = h.Weathercode[idx]
		}
		entries[i] = HourlyEntry{
			Time:                     h.Time[idx],
			Temperature2m:            h.Temperature2m[idx],
			RelativeHumidity2m:       hum,
			WindSpeed10m:             h.WindSpeed10m[idx],
			PrecipitationProbability: prob,
			Weathercode:              wc,
		}
		temps[i] = h.Temperature2m[idx]
		winds[i] = h.WindSpeed10m[idx]
		rainProbs[i] = prob
		if prob > maxRainProb {
			maxRainProb = prob
		}
	}

	data.HourlyData = entries
	data.TempChart = buildChart(temps, h.Time[start:end])
	data.WindChart = buildChart(winds, h.Time[start:end])
	data.MaxRainProb = maxRainProb
	data.Condition = wmoCondition(weather.Current.Weathercode)
	data.RainChart = buildRainChart(rainProbs, h.Time[start:end])

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := page.Execute(w, data); err != nil {
		log.Printf("error: template render failed for %q: %v", city, err)
	}
}

func serveAPI(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, lat, lon := parseLocation(r)

	weather, err := fetchWeather(ctx, lat, lon)
	if err != nil {
		log.Printf("error: weather fetch failed for API request (%.4f, %.4f): %v", lat, lon, err)
		w.Header().Set("Content-Type", "application/json")
		http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(weather)
}

// ── Entry point ───────────────────────────────────────────────

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Initialize OTel (traces + metrics + logs). Config is entirely env-var driven.
	// If OTEL_EXPORTER_OTLP_ENDPOINT is unset, OTel is skipped entirely.
	otelShutdown, err := setupOTel(ctx)
	if err != nil {
		log.Printf("otel init: %v — continuing without telemetry", err)
		otelShutdown = func(context.Context) error { return nil }
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		log.Println("otel disabled (OTEL_EXPORTER_OTLP_ENDPOINT not set)")
	}

	// Bridge the stdlib log package to OTel logs so all process output is captured.
	// Each log line is emitted as an OTel log record and still mirrored to stderr.
	log.SetOutput(newOtelLogWriter())

	// Initialize the upstream-API latency histogram now that the MeterProvider is set.
	fetchDuration, _ = otel.Meter("weather-service").Float64Histogram(
		"weather.api.fetch.duration",
		metric.WithDescription("Latency of Open-Meteo upstream API calls"),
		metric.WithUnit("s"),
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/", serveIndex)
	mux.HandleFunc("/api/weather", serveAPI)

	// Wrap the mux with the OTel HTTP middleware. It creates a server span per request,
	// propagates trace context, and records http.server.request.duration metrics.
	handler := otelhttp.NewHandler(mux, "weather-service",
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return r.Method + " " + r.URL.Path
		}),
	)

	srv := &http.Server{Addr: listenAddr, Handler: handler}

	// Graceful shutdown: drain HTTP then flush OTel pipelines.
	go func() {
		<-ctx.Done()
		log.Println("shutting down…")
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		if err := otelShutdown(shutCtx); err != nil {
			log.Printf("otel shutdown: %v", err)
		}
	}()

	log.Printf("weather service running at http://localhost%s", listenAddr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
