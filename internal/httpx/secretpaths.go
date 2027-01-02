package httpx

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// RedactedSegment replaces a secret path segment in what telemetry sees.
const RedactedSegment = "{code}"

// RedactPath returns path with everything after the first of prefixes
// replaced by RedactedSegment, and whether it changed anything. A prefix
// such as "/auth/reset/" turns "/auth/reset/abc" into "/auth/reset/{code}".
//
// It matches a prefix by its segments, wherever they are in the path, so a
// path that a proxy or a person rewrote still matches: one with repeated or
// encoded slashes, dot segments, another letter case or a path in front.
// The cost is that an unrelated path with the same segments, such as a file
// under auth/reset in a Repo, loses its last part in telemetry.
func RedactPath(path string, prefixes []string) (string, bool) {
	segs := pathSegments(path)
	// Dot segments can hide a prefix (/auth/x/../reset/abc) or split one
	// from its code, so look both before and after resolving them.
	for _, view := range [][]string{segs, resolveDotDot(segs)} {
		first, match := -1, ""
		for _, p := range prefixes {
			want := pathSegments(p)
			if i := indexSegments(view, want); i >= 0 && len(view) > i+len(want) && (first < 0 || i < first) {
				first, match = i, p
			}
		}
		if first > 0 {
			return "/" + strings.Join(view[:first], "/") + match + RedactedSegment, true
		}
		if first == 0 {
			return match + RedactedSegment, true
		}
	}
	return path, false
}

// maxPathDecodes bounds how many layers of percent-encoding pathSegments
// removes. net/url has removed one already, and each proxy that encodes a
// path again adds one.
const maxPathDecodes = 4

// pathSegments splits a path at slashes, encoded or not, without its empty
// and "." segments.
func pathSegments(path string) []string {
	for range maxPathDecodes {
		decoded := decodePercent(path)
		if decoded == path {
			break
		}
		path = decoded
	}
	var segs []string
	for s := range strings.FieldsFuncSeq(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if s != "." {
			segs = append(segs, s)
		}
	}
	return segs
}

// decodePercent removes one layer of percent-encoding. Unlike
// url.PathUnescape it keeps a malformed escape and decodes the rest.
func decodePercent(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if b, err := hex.DecodeString(s[i+1 : i+3]); err == nil {
				out = append(out, b[0])
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

// resolveDotDot returns segs with each ".." and the segment before it removed.
func resolveDotDot(segs []string) []string {
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		if s != ".." {
			out = append(out, s)
		} else if len(out) > 0 {
			out = out[:len(out)-1]
		}
	}
	return out
}

// indexSegments returns the index of the first run of want in segs, in any
// letter case, or -1.
func indexSegments(segs, want []string) int {
	for i := 0; i+len(want) <= len(segs); i++ {
		if slices.EqualFunc(segs[i:i+len(want)], want, strings.EqualFold) {
			return i
		}
	}
	return -1
}

type originalURLKey struct{}

type originalURL struct {
	url        *url.URL
	requestURI string
}

// HideSecretPaths wraps a tracing middleware, such as otelhttp's, so it
// never sees the parts of a URL that can carry a secret. The query string
// can hold a signature, a token or a sign-in code, and some paths hold an
// invite, password reset or email confirmation code. What the middleware
// records from a URL changes between its versions, so it gets a copy of the
// request with no query string, and with the code in those paths replaced
// by RedactedSegment. The handler inside it gets the real URL back.
func HideSecretPaths(trace func(http.Handler) http.Handler, prefixes ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		restore := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			orig, ok := r.Context().Value(originalURLKey{}).(originalURL)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			inner := r.WithContext(r.Context())
			inner.URL, inner.RequestURI = orig.url, orig.requestURI
			// The router sets Pattern, which otelhttp reads afterwards for
			// http.route.
			defer func() { r.Pattern = inner.Pattern }()
			next.ServeHTTP(w, inner)
		})
		traced := trace(restore)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path, _ := RedactPath(r.URL.Path, prefixes)
			hidden := r.WithContext(context.WithValue(r.Context(), originalURLKey{}, originalURL{url: r.URL, requestURI: r.RequestURI}))
			// Copy only the parts that are safe to record: the query string,
			// the fragment and any user information stay behind.
			hidden.URL = &url.URL{Scheme: r.URL.Scheme, Host: r.URL.Host, Path: path}
			hidden.RequestURI = hidden.URL.RequestURI()
			traced.ServeHTTP(w, hidden)
		})
	}
}
