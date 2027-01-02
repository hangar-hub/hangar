package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hangar-hub/hangar/internal/auth"
	"github.com/hangar-hub/hangar/internal/config"
	"github.com/hangar-hub/hangar/internal/httpx"
	"github.com/hangar-hub/hangar/internal/model"
	"github.com/hangar-hub/hangar/internal/telemetry"
)

// TestAccountLinksInTelemetry opens invite, reset and email confirmation
// links on a full server under the spellings a proxy or a person can give
// them, and checks that the codes are in no log line, span or metric, and
// that each link still works afterwards.
func TestAccountLinksInTelemetry(t *testing.T) {
	col := &otlpCollector{bodies: map[string][][]byte{}}
	colSrv := httptest.NewServer(col)
	defer colSrv.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", colSrv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "none")

	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Telemetry.Traces, cfg.Telemetry.Metrics, cfg.Telemetry.Logs = "otlp", "otlp", "otlp"
	cfg.Telemetry.LogLevel, cfg.Telemetry.LogFormat = "debug", "json"
	_, err := config.EnsureSecrets(cfg)
	require.NoError(t, err)
	var stdout syncBuffer
	tel, err := telemetry.Setup(ctx, telemetry.Options{Config: cfg.Telemetry, Version: version, Role: cfg.Server.Role, Stdout: &stdout})
	require.NoError(t, err)
	d, err := openDatabase(ctx, cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	require.NoError(t, d.Migrate(ctx))
	blobs, err := openBlobStore(ctx, cfg, tel)
	require.NoError(t, err)
	in, err := newInstance(ctx, cfg, tel, d, blobs)
	require.NoError(t, err)
	t.Cleanup(func() { in.close(ctx) })
	h, err := newHandler(ctx, in, newHealth(in.db, in.blobs), false)
	require.NoError(t, err)

	send := func(method, target, body string) int {
		req := httptest.NewRequest(method, "http://hangar.example.com"+target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}

	alice, err := in.auth.Users.Create(ctx, auth.NewUser{Username: "alice", Password: "a long enough password 1"}, model.System())
	require.NoError(t, err)
	email := "alice@example.com"
	_, err = in.auth.UpdateProfile(ctx, alice.Principal(model.AuthSession), auth.ProfileUpdate{Email: &email}, "", "")
	require.NoError(t, err)
	invite, err := in.auth.CreateInvite(ctx, auth.InviteParams{}, model.System())
	require.NoError(t, err)
	confirm, err := in.auth.CreateEmailLink(ctx, alice.ID, email, model.System())
	require.NoError(t, err)
	reset, err := in.auth.CreateResetLink(ctx, alice.ID, model.System())
	require.NoError(t, err)

	codes := map[string]string{}
	for _, l := range []struct {
		prefix string
		link   *auth.Link
		body   string
		status int
	}{
		{auth.InvitePath, invite, `{"username":"newcomer","email":"newcomer@example.com","password":"a long enough password 3"}`, http.StatusCreated},
		{auth.EmailPath, confirm, "", http.StatusNoContent},
		{auth.ResetPath, reset, `{"password":"a long enough password 2"}`, http.StatusOK},
	} {
		code := l.link.URL[strings.LastIndex(l.link.URL, "/")+1:]
		codes[l.prefix] = code
		page := strings.Trim(l.prefix, "/")             // auth/reset
		_, kind, _ := strings.Cut(page, "/")            // reset
		twice := strings.ReplaceAll(page, "/", "%252F") // auth%252Freset
		for _, target := range []string{
			"/" + page + "/" + code,
			"//" + page + "/" + code,
			"/auth//" + kind + "/" + code,
			"/" + page + "//" + code,
			"/./" + page + "/" + code,
			"/" + page + "/./" + code,
			"/" + page + "/%2e/" + code,
			"/auth/x/../" + kind + "/" + code,
			"/hangar/" + page + "/" + code,
			"/" + strings.ToUpper(page) + "/" + code,
			"/%61uth/" + kind + "/" + code,
			"/auth%2F" + kind + "%2F" + code,
			"/" + twice + "%252F" + code,
		} {
			send(http.MethodGet, target, "")
			// A body that is not JSON leaves the invite and reset codes
			// unused. Confirming an email needs only the code, so leave
			// that link to the last step.
			if l.prefix != auth.EmailPath {
				send(http.MethodPost, target, "{")
			}
		}
		require.Equal(t, l.status, send(http.MethodPost, l.prefix+code, l.body), "the %s link still works", kind)
	}

	shutdownCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	require.NoError(t, tel.Shutdown(shutdownCtx))
	for _, signal := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		require.NotEmpty(t, col.bodies[signal], signal)
	}
	exported, logs := col.all(), stdout.Bytes()
	for prefix, code := range codes {
		require.True(t, bytes.Contains(exported, []byte(prefix+httpx.RedactedSegment)), "the collector got the %s spans", prefix)
		require.False(t, bytes.Contains(exported, []byte(code)), "OTLP export contains the %s code", prefix)
		require.False(t, bytes.Contains(logs, []byte(code)), "stdout logs contain the %s code", prefix)
	}
}
