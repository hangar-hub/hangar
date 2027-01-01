package httpx_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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

var linkPrefixes = []string{"/auth/invite/", "/auth/reset/", "/auth/email/"}

// linkSpellings are request targets for an account link, with KIND and CODE
// to fill in, and the url.path each one must give.
var linkSpellings = []struct{ target, want string }{
	{"/auth/KIND/CODE", "/auth/KIND/{code}"},
	{"/auth/KIND/CODE/", "/auth/KIND/{code}"},
	{"/auth/KIND/CODE/extra", "/auth/KIND/{code}"},
	{"/auth/KIND/CODE?x=1", "/auth/KIND/{code}"},
	// Repeated slashes.
	{"//auth/KIND/CODE", "/auth/KIND/{code}"},
	{"/auth//KIND/CODE", "/auth/KIND/{code}"},
	{"/auth/KIND//CODE", "/auth/KIND/{code}"},
	{"///auth///KIND///CODE", "/auth/KIND/{code}"},
	// Dot segments, plain and encoded.
	{"/./auth/KIND/CODE", "/auth/KIND/{code}"},
	{"/auth/./KIND/CODE", "/auth/KIND/{code}"},
	{"/auth/KIND/./CODE", "/auth/KIND/{code}"},
	{"/auth/KIND/%2e/CODE", "/auth/KIND/{code}"},
	{"/auth/x/../KIND/CODE", "/auth/KIND/{code}"},
	{"/x/../auth/KIND/CODE", "/x/../auth/KIND/{code}"},
	{"/auth/x/%2E%2e/KIND/CODE", "/auth/KIND/{code}"},
	{"/auth/KIND/x/../CODE", "/auth/KIND/{code}"},
	{"/auth/KIND/CODE/../other", "/auth/KIND/{code}"},
	{"/auth/KIND/../KIND/CODE", "/auth/KIND/{code}"},
	// A path in front, and another letter case.
	{"/hangar/auth/KIND/CODE", "/hangar/auth/KIND/{code}"},
	{"/a/b//auth/KIND/CODE", "/a/b/auth/KIND/{code}"},
	{"/AUTH/KIND/CODE", "/auth/KIND/{code}"},
	{"/Auth/KIND/CODE", "/auth/KIND/{code}"},
	// Percent-encoding, once, and again by a proxy.
	{"/%61uth/KIND/CODE", "/auth/KIND/{code}"},
	{"/auth%2FKIND%2FCODE", "/auth/KIND/{code}"},
	{"/auth%2fKIND/CODE", "/auth/KIND/{code}"},
	{"/%2561uth/KIND/CODE", "/auth/KIND/{code}"},
	{"/auth%252FKIND%252FCODE", "/auth/KIND/{code}"},
	{"/auth%25252FKIND%25252FCODE", "/auth/KIND/{code}"},
	{"/auth/%252e/KIND/CODE", "/auth/KIND/{code}"},
	{"/100%25/auth%252FKIND/CODE", "/100%/auth/KIND/{code}"},
	{"/auth%5CKIND%5CCODE", "/auth/KIND/{code}"},
}

// TestHideSecretPathsCoversEverySpelling sends each spelling of an invite,
// reset and email confirmation link through otelhttp and checks that the
// code is on no span or metric, and that the handler gets the request as
// the client sent it.
func TestHideSecretPathsCoversEverySpelling(t *testing.T) {
	const code = "secret-code-4f2a9c"
	for _, kind := range []string{"invite", "reset", "email"} {
		for _, c := range linkSpellings {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				fill := strings.NewReplacer("KIND", kind, "CODE", code).Replace
				target := fill(c.target)
				t.Run(method+" "+target, func(t *testing.T) {
					spans := tracetest.NewSpanRecorder()
					tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
					reader := sdkmetric.NewManualReader()
					mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
					var gotURL url.URL
					var gotURI string
					h := httpx.HideSecretPaths(func(next http.Handler) http.Handler {
						return otelhttp.NewHandler(next, "http", otelhttp.WithTracerProvider(tp), otelhttp.WithMeterProvider(mp))
					}, linkPrefixes...)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						gotURL, gotURI = *r.URL, r.RequestURI
						w.WriteHeader(http.StatusNoContent)
					}))

					sent := httptest.NewRequest(method, "http://hangar.example.com/", nil)
					u, err := url.ParseRequestURI(target)
					require.NoError(t, err)
					sent.URL, sent.RequestURI = u, target
					wantURL := *u
					h.ServeHTTP(httptest.NewRecorder(), sent)

					require.Equal(t, wantURL, gotURL, "the handler gets the URL as sent")
					require.Equal(t, target, gotURI, "the handler gets the request target as sent")
					require.Equal(t, wantURL, *sent.URL, "the caller's request is unchanged")

					ended := spans.Ended()
					require.Len(t, ended, 1)
					require.NotContains(t, ended[0].Name(), code)
					var path string
					for _, a := range ended[0].Attributes() {
						require.NotContains(t, a.Value.String(), code, "attribute %s", a.Key)
						if a.Key == attribute.Key("url.path") {
							path = a.Value.AsString()
						}
					}
					require.Equal(t, fill(c.want), path)

					var rm metricdata.ResourceMetrics
					require.NoError(t, reader.Collect(context.Background(), &rm))
					require.NotEmpty(t, rm.ScopeMetrics)
					require.NotContains(t, fmt.Sprintf("%+v", rm), code, "metrics")
				})
			}
		}
	}
}

// TestRedactPathKeepsOtherPaths checks that paths without an account link
// reach telemetry exactly as they came.
func TestRedactPathKeepsOtherPaths(t *testing.T) {
	for _, p := range []string{
		"", "/", "*", "/auth", "/auth/", "/auth/login", "/auth/reset", "/auth/reset/", "/auth/reset//", "/auth/reset/.",
		"/auth/resets/abc", "/xauth/reset/abc", "/auth/x/reset/abc", "/reset/abc", "/invite/auth/abc",
		"/alice/m/resolve/main/a%20b.txt", "/alice//m/./tree/../main", "/alice/m/resolve/main/100%", "/alice/m/resolve/main/%zz%2",
	} {
		got, changed := httpx.RedactPath(p, linkPrefixes)
		require.Equal(t, p, got)
		require.False(t, changed, p)
	}
}
