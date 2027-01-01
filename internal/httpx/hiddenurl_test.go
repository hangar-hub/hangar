package httpx_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/hangar-hub/hangar/internal/httpx"
)

// TestHideSecretPathsKeepsQueryFromTracing checks what the tracing
// middleware itself is given, so the result does not depend on which
// attributes a version of otelhttp records.
func TestHideSecretPathsKeepsQueryFromTracing(t *testing.T) {
	const secret = "query-secret-91b3"
	for _, target := range []string{
		"/api/models/a/b?token=" + secret,
		"/api/models/a/b?access_token=" + secret + "&x=1",
		"/api/models/a/b?TOKEN=" + secret,
		"/api/models/a/b?%74oken=" + secret,
		"/auth/oidc/k/callback?code=" + secret + "&state=" + secret,
		"/api/hangar/v1/exports/x.zip?exp=1&scope=x&sig=" + secret,
		"/xet-cas/v1/xorb-data/x/0?e=1&s=" + secret,
		"/auth/login?redirect=%2Fauth%2Freset%2F" + secret,
		"/auth/reset/code?x=" + secret,
		"/a/b?" + secret,
		"/a/b?a=1;token=" + secret,
		"/a%20b/c%2Fd?token=" + secret,
		"http://user:" + secret + "@hangar.example.com/a/b",
	} {
		t.Run(target, func(t *testing.T) {
			u, err := url.ParseRequestURI(target)
			require.NoError(t, err)
			sent := httptest.NewRequest(http.MethodGet, "http://hangar.example.com/", nil)
			sent.URL, sent.RequestURI = u, target
			want := *u

			var before, after string
			handled := false
			h := httpx.HideSecretPaths(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					before = r.URL.String() + " " + r.RequestURI
					next.ServeHTTP(w, r)
					after = r.URL.String() + " " + r.RequestURI
				})
			}, "/auth/reset/")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				handled = true
				require.Equal(t, want, *r.URL, "the handler gets the URL as sent")
				require.Equal(t, target, r.RequestURI, "the handler gets the request target as sent")
			}))
			h.ServeHTTP(httptest.NewRecorder(), sent)

			require.True(t, handled)
			require.NotEmpty(t, before)
			require.NotContains(t, before, secret)
			require.NotContains(t, before, "?")
			require.Equal(t, before, after, "the tracing middleware sees the same URL after the handler ran")
			require.Equal(t, want, *sent.URL, "the caller's request is unchanged")
		})
	}
}

// TestHideSecretPathsKeepsRoutePattern checks that otelhttp still learns the
// route template from a router inside it, for the http.route of its metrics.
func TestHideSecretPathsKeepsRoutePattern(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/reset/{code}", func(http.ResponseWriter, *http.Request) {})
	h := httpx.HideSecretPaths(func(next http.Handler) http.Handler {
		return otelhttp.NewHandler(next, "http", otelhttp.WithTracerProvider(tp), otelhttp.WithMeterProvider(mp))
	}, "/auth/reset/")(mux)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/auth/reset/abc?x=1", nil))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	routes := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if d, ok := m.Data.(metricdata.Histogram[float64]); ok && m.Name == "http.server.request.duration" {
				for _, p := range d.DataPoints {
					v, _ := p.Attributes.Value(attribute.Key("http.route"))
					routes[v.AsString()] = true
				}
			}
		}
	}
	require.Equal(t, map[string]bool{"/auth/reset/{code}": true}, routes)
}
