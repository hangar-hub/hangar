package xet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/hangar-hub/hangar/internal/blob"
	"github.com/hangar-hub/hangar/internal/httpx"
	"github.com/hangar-hub/hangar/internal/model"
	"github.com/hangar-hub/hangar/internal/telemetry"
)

// DefaultHeartbeat is how often /v2/shards repeats its last frame while it
// works, as the Hub's CAS does (about every 20 seconds), so proxies with
// idle timeouts keep the connection open.
const DefaultHeartbeat = 20 * time.Second

// maxTelemetryBody bounds the discarded telemetry body.
const maxTelemetryBody = 1 << 20

// HandlerOptions configure the CAS handler.
type HandlerOptions struct {
	// CASURL is the casUrl clients get. Its path is the prefix of the CAS
	// routes: /xet-cas by default, or none when CAS has its own hostname.
	CASURL string
	// Heartbeat is the /v2/shards heartbeat interval. Zero means DefaultHeartbeat.
	Heartbeat time.Duration
	// ShardIngests is how many shard uploads one Namespace may have in
	// progress at once. Zero means DefaultShardIngests.
	ShardIngests int
	// ShardQueueWait is how long a shard upload waits for one of its
	// Namespace's slots before it gets 429. Zero means DefaultShardQueueWait.
	ShardQueueWait time.Duration
	// Log receives errors; nil discards them.
	Log *slog.Logger
	// Reader serves Xet downloads (read.go); nil turns the download
	// endpoints off.
	Reader Reader
}

// Handler serves the Xet CAS upload endpoints (03-hf-api.md "Xet"):
//
//	GET  {prefix}/v1/chunks/{prefix}/{hash}  always 404 (no global deduplication)
//	POST {prefix}/v1/xorbs/{prefix}/{hash}   {"was_inserted": bool}
//	POST {prefix}/v1/shards                  {"result": 1}
//	POST {prefix}/v2/shards                  NDJSON progress with heartbeats
//	POST /v1/telemetry                       200, body discarded
//
// and, with a Reader, the download endpoints:
//
//	GET  {prefix}/v1/reconstructions/{hash}  the file's terms and xorb URLs
//	GET  {prefix}/v1/xorb-data/{oid}/{n}     a virtual xorb, signed URL
//
// /v2/reconstructions answers 404, so hf_xet falls back to v1.
//
// It authenticates every call with the CAS token itself, so it must be
// mounted where Hub authentication does not reject CAS tokens. Bodies are
// bounded as they are read (MaxXorbSize, MaxShardSize). A shard upload
// takes one of its Namespace's ShardIngests slots before its body is read
// and keeps it until the shard is processed; one that finds no free slot
// within ShardQueueWait gets 429, which hf_xet retries. The slots are per
// process.
type Handler struct {
	ing       Ingestor
	rd        Reader
	prefix    string
	heartbeat time.Duration
	slots     *ingestSlots
	queueWait time.Duration
	log       *slog.Logger
}

// NewHandler returns the CAS handler.
func NewHandler(ing Ingestor, o HandlerOptions) (*Handler, error) {
	if ing == nil {
		return nil, errors.New("xet: NewHandler needs an Ingestor")
	}
	u, err := url.Parse(o.CASURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("xet: CAS URL %q is not an absolute URL", o.CASURL)
	}
	h := &Handler{ing: ing, rd: o.Reader, prefix: strings.TrimRight(u.EscapedPath(), "/"), heartbeat: o.Heartbeat, log: o.Log}
	if h.heartbeat <= 0 {
		h.heartbeat = DefaultHeartbeat
	}
	ingests := o.ShardIngests
	if ingests <= 0 {
		ingests = DefaultShardIngests
	}
	h.slots = newIngestSlots(ingests)
	h.queueWait = o.ShardQueueWait
	if h.queueWait <= 0 {
		h.queueWait = DefaultShardQueueWait
	}
	if h.log == nil {
		h.log = slog.New(slog.DiscardHandler)
	}
	return h, nil
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	httpx.SetProtocol(r.Context(), telemetry.ProtocolXet)
	p := r.URL.EscapedPath()
	// hf_xet drops casUrl's path for telemetry (research §1.3).
	if p == "/v1/telemetry" || p == h.prefix+"/v1/telemetry" {
		h.telemetry(w, r)
		return
	}
	rest, ok := strings.CutPrefix(p, h.prefix+"/")
	if !ok {
		httpx.WriteError(w, r, http.StatusNotFound, "", "Not found.")
		return
	}
	segs := strings.Split(rest, "/")
	switch {
	case len(segs) == 4 && segs[0] == "v1" && segs[1] == "chunks":
		h.route(w, r, "/v1/chunks/{prefix}/{hash}", http.MethodGet, false, h.chunk)
	case len(segs) == 4 && segs[0] == "v1" && segs[1] == "xorbs":
		h.route(w, r, "/v1/xorbs/{prefix}/{hash}", http.MethodPost, true, func(w http.ResponseWriter, r *http.Request, c *Claims) {
			h.xorb(w, r, c, segs[3])
		})
	case len(segs) == 2 && segs[0] == "v1" && segs[1] == "shards":
		h.route(w, r, "/v1/shards", http.MethodPost, true, h.shardV1)
	case len(segs) == 2 && segs[0] == "v2" && segs[1] == "shards":
		h.route(w, r, "/v2/shards", http.MethodPost, true, h.shardV2)
	case h.rd != nil && len(segs) == 3 && segs[0] == "v1" && segs[1] == "reconstructions":
		h.route(w, r, "/v1/reconstructions/{hash}", http.MethodGet, false, func(w http.ResponseWriter, r *http.Request, c *Claims) {
			h.reconstruction(w, r, c, segs[2])
		})
	case h.rd != nil && len(segs) == 4 && segs[0] == "v1" && segs[1] == "xorb-data":
		h.xorbData(w, r, segs[2], segs[3])
	default:
		httpx.WriteError(w, r, http.StatusNotFound, "", "Not found.")
	}
}

// route checks the method and the CAS token, then calls fn.
func (h *Handler) route(w http.ResponseWriter, r *http.Request, route, method string, write bool,
	fn func(http.ResponseWriter, *http.Request, *Claims),
) {
	httpx.SetRoute(r.Context(), h.prefix+route)
	if r.Method != method && (method != http.MethodGet || r.Method != http.MethodHead) {
		w.Header().Set("Allow", method)
		httpx.WriteError(w, r, http.StatusMethodNotAllowed, "", "Method not allowed.")
		return
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.TrimSpace(tok) == "" {
		httpx.WriteError(w, r, http.StatusUnauthorized, "", "A Xet access token is required.")
		return
	}
	c, err := h.ing.VerifyToken(r.Context(), strings.TrimSpace(tok))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if write && c.Scope != ScopeWrite {
		h.fail(w, r, ErrScope)
		return
	}
	httpx.SetRepo(r.Context(), c.Repo)
	p := model.Principal{Kind: model.PrincipalUser, UserID: c.UserID, Username: c.Username, Method: model.AuthXet}
	if c.UserID == uuid.Nil {
		// A read token issued to an anonymous reader of a public Repo.
		p = model.Principal{Kind: model.PrincipalAnonymous, Method: model.AuthXet}
	}
	httpx.SetPrincipal(r.Context(), p)
	fn(w, r, c)
}

// status maps an error to its HTTP status and the message users see.
func (h *Handler) status(err error) (int, string) {
	switch {
	case errors.Is(err, ErrInvalidToken):
		return http.StatusUnauthorized, "The Xet access token is invalid or has expired."
	case errors.Is(err, ErrScope):
		return http.StatusForbidden, "The Xet access token does not allow this."
	case errors.Is(err, ErrRejected):
		return http.StatusBadRequest, RejectMessage
	case errors.Is(err, ErrUnknownXorb):
		return http.StatusBadRequest, UnknownXorbMessage
	case errors.Is(err, ErrBusy):
		return http.StatusTooManyRequests, "Too many uploads are being processed for this Namespace. Try again shortly."
	case errors.Is(err, ErrTooLarge):
		if detail, ok := strings.CutPrefix(err.Error(), ErrTooLarge.Error()+": "); ok {
			return http.StatusRequestEntityTooLarge, "The upload is too large: " + detail + "."
		}
		return http.StatusRequestEntityTooLarge, "The upload is too large."
	case errors.Is(err, ErrBlocked):
		return http.StatusForbidden, strings.TrimPrefix(err.Error(), ErrBlocked.Error()+": ")
	case errors.Is(err, ErrUnknownFile):
		return http.StatusNotFound, "File not found."
	case errors.Is(err, ErrRangeNotSatisfiable):
		return http.StatusRequestedRangeNotSatisfiable, "The requested range is not satisfiable."
	case errors.Is(err, ErrBadXorb), errors.Is(err, ErrBadShard):
		return http.StatusBadRequest, strings.TrimPrefix(err.Error(), "xet: ")
	default:
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return http.StatusRequestEntityTooLarge, "The upload is too large."
		}
		return http.StatusInternalServerError, "Internal error."
	}
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		return // the client went away
	}
	status, msg := h.status(err)
	if status >= 500 {
		h.log.ErrorContext(r.Context(), "Xet CAS request failed", "path", r.URL.Path, "error", err)
	}
	if status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", shardRetryAfter)
	}
	httpx.WriteError(w, r, status, "", msg)
}

// chunk answers the global deduplication query. Hangar has no global chunk
// deduplication, so every chunk is unknown and the client uploads it.
func (h *Handler) chunk(w http.ResponseWriter, r *http.Request, _ *Claims) {
	httpx.WriteError(w, r, http.StatusNotFound, "", "Chunk not found.")
}

func (h *Handler) xorb(w http.ResponseWriter, r *http.Request, c *Claims, hash string) {
	if !ValidHash(hash) {
		h.fail(w, r, fmt.Errorf("%w: %q is not a xorb hash", ErrBadXorb, hash))
		return
	}
	if r.ContentLength > MaxXorbSize {
		h.fail(w, r, ErrTooLarge)
		return
	}
	// Bound the body as it is read, so no Ingestor can read past the limit
	// whatever the declared length (chunked bodies declare none).
	body := http.MaxBytesReader(w, r.Body, MaxXorbSize)
	inserted, err := h.ing.PutXorb(r.Context(), c, hash, body, r.ContentLength)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, map[string]bool{"was_inserted": inserted})
}

// readShard takes one of the Namespace's shard ingest slots, then reads
// the whole shard body, bounded by MaxShardSize as it is read, before any
// response is written: HTTP/1.1 bodies may become unreadable once a
// streamed response starts. The slot is taken first, so uploads waiting
// for one hold no body in memory. The caller calls release when the shard
// is processed.
func (h *Handler) readShard(w http.ResponseWriter, r *http.Request, c *Claims) (b []byte, release func(), ok bool) {
	if r.ContentLength > MaxShardSize {
		h.fail(w, r, ErrTooLarge)
		return nil, nil, false
	}
	release, err := h.slots.acquire(r.Context(), c.Repo.Namespace, h.queueWait)
	if err != nil {
		h.fail(w, r, err)
		return nil, nil, false
	}
	b, err = io.ReadAll(http.MaxBytesReader(w, r.Body, MaxShardSize))
	if err != nil {
		release()
		h.fail(w, r, err)
		return nil, nil, false
	}
	return b, release, true
}

func (h *Handler) shardV1(w http.ResponseWriter, r *http.Request, c *Claims) {
	b, release, ok := h.readShard(w, r, c)
	if !ok {
		return
	}
	defer release()
	if _, err := h.ing.AcceptShard(r.Context(), c, bytes.NewReader(b), int64(len(b)), nil); err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, map[string]int{"result": 1})
}

// shardV2 streams progress as NDJSON (docs/research/xet-upload-research.md
// §2.3). The status is 200 once streaming starts; the terminal `result` or
// `error` frame decides the outcome. While the shard is processed, the
// last frame is repeated every heartbeat interval, so proxies with idle
// timeouts (such as Cloudflare's 100 seconds) keep the connection open.
func (h *Handler) shardV2(w http.ResponseWriter, r *http.Request, c *Claims) {
	b, release, ok := h.readShard(w, r, c)
	if !ok {
		return
	}
	// Every return below waits for the ingest goroutine, so the slot is
	// held until the shard is processed.
	defer release()
	ctx := r.Context()
	events := make(chan ShardEvent, 64)
	type outcome struct{ err error }
	done := make(chan outcome, 1)
	go func() {
		_, err := h.ing.AcceptShard(ctx, c, bytes.NewReader(b), int64(len(b)), func(e ShardEvent) {
			// The handler writes the terminal frame itself.
			if e.Type == EventResult || e.Type == EventError {
				return
			}
			select {
			case events <- e:
			case <-ctx.Done():
			}
		})
		done <- outcome{err}
	}()

	hdr := w.Header()
	hdr.Set("Content-Type", "application/x-ndjson")
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	last := ShardEvent{Type: EventValidating}
	write := func(e ShardEvent) bool {
		line, err := json.Marshal(e)
		if err != nil {
			return false
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !write(last) {
		<-done
		return
	}
	tick := time.NewTicker(h.heartbeat)
	defer tick.Stop()
	for {
		select {
		case e := <-events:
			last = e
			if !write(e) {
				<-done
				return
			}
		case <-tick.C:
			if !write(last) {
				<-done
				return
			}
		case o := <-done:
			// Send progress frames still queued, then the terminal frame.
			for drained := false; !drained; {
				select {
				case e := <-events:
					write(e)
				default:
					drained = true
				}
			}
			if o.err == nil {
				write(ShardEvent{Type: EventResult})
				return
			}
			if ctx.Err() != nil {
				return
			}
			status, msg := h.status(o.err)
			if status >= 500 {
				h.log.ErrorContext(ctx, "Xet shard upload failed", "error", o.err)
			}
			write(ShardEvent{Type: EventError, Message: msg, Retryable: status >= 500})
			return
		}
	}
}

// telemetry accepts hf_xet's fire-and-forget telemetry and discards it.
func (h *Handler) telemetry(w http.ResponseWriter, r *http.Request) {
	httpx.SetRoute(r.Context(), "/v1/telemetry")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		httpx.WriteError(w, r, http.StatusMethodNotAllowed, "", "Method not allowed.")
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxTelemetryBody))
	w.WriteHeader(http.StatusOK)
}

// reconstruction serves GET {prefix}/v1/reconstructions/{hash}: how to
// rebuild the file, or the range the Range header names, from virtual
// xorbs.
func (h *Handler) reconstruction(w http.ResponseWriter, r *http.Request, c *Claims, hash string) {
	rec, err := h.rd.Reconstruct(r.Context(), c, hash, parseByteRange(r.Header.Get("Range")))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, r, http.StatusOK, rec)
}

// xorbData serves GET {prefix}/v1/xorb-data/{oid}/{n}?e=&s=: bytes of a
// virtual xorb. hf_xet sends no token to xorb URLs, so the URL is signed;
// a bad or expired signature gets 403, after which hf_xet asks for the
// reconstruction again.
func (h *Handler) xorbData(w http.ResponseWriter, r *http.Request, oid, n string) {
	httpx.SetRoute(r.Context(), h.prefix+"/v1/xorb-data/{oid}/{n}")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", http.MethodGet)
		httpx.WriteError(w, r, http.StatusMethodNotAllowed, "", "Method not allowed.")
		return
	}
	q := r.URL.Query()
	xorb, err1 := strconv.Atoi(n)
	exp, err2 := strconv.ParseInt(q.Get("e"), 10, 64)
	if err1 != nil || err2 != nil || !model.IsSHA256(oid) {
		httpx.WriteError(w, r, http.StatusNotFound, "", "Not found.")
		return
	}
	rng := parseByteRange(r.Header.Get("Range"))
	rc, got, total, err := h.rd.OpenXorbData(r.Context(), XorbRef{OID: oid, Xorb: xorb, Expires: exp, Sig: q.Get("s")}, rng)
	if err != nil {
		if errors.Is(err, ErrInvalidToken) {
			httpx.WriteError(w, r, http.StatusForbidden, "", "The xorb URL is invalid or has expired.")
			return
		}
		if errors.Is(err, ErrRangeNotSatisfiable) {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(total, 10))
		}
		h.fail(w, r, err)
		return
	}
	defer func() { _ = rc.Close() }()
	hdr := w.Header()
	hdr.Set("Content-Type", "application/octet-stream")
	hdr.Set("Accept-Ranges", "bytes")
	hdr.Set("Content-Length", strconv.FormatInt(got.End-got.Start+1, 10))
	status := http.StatusOK
	if rng != nil {
		hdr.Set("Content-Range", "bytes "+strconv.FormatInt(got.Start, 10)+"-"+strconv.FormatInt(got.End, 10)+"/"+strconv.FormatInt(total, 10))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, rc); err != nil && r.Context().Err() == nil {
		h.log.WarnContext(r.Context(), "xorb download interrupted", "oid", oid, "xorb", xorb, "error", err)
	}
}

// parseByteRange parses a Range header of one byte range. It returns nil,
// so the whole body is sent, for no header and for one it cannot parse or
// that names several ranges (RFC 9110 section 14.2 lets a server ignore
// them). A suffix range, bytes=-N, has Start -N.
func parseByteRange(v string) *blob.Range {
	spec, ok := strings.CutPrefix(strings.TrimSpace(v), "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return nil
	}
	a, b, ok := strings.Cut(spec, "-")
	if !ok {
		return nil
	}
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" {
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n < 0 {
			return nil
		}
		if n == 0 {
			// bytes=-0 asks for no bytes: not satisfiable.
			return &blob.Range{Start: math.MaxInt64, End: -1}
		}
		return &blob.Range{Start: -n, End: -1}
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 {
		return nil
	}
	end := int64(-1)
	if b != "" {
		if end, err = strconv.ParseInt(b, 10, 64); err != nil || end < start {
			return nil
		}
	}
	return &blob.Range{Start: start, End: end}
}
