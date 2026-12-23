package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// tokenTTL is the lifetime stamped onto matchmaker tokens whose upstream
	// ExpiresAt is already in the past (Impostor's TokenController defaults to
	// 2012-12-21T00:00:00). The Switch client checks Content.ExpiresAt >= UtcNow
	// before reusing a cached token, so an expired timestamp forces a fresh
	// POST /api/user on every matchmaker call.
	tokenTTL = 24 * time.Hour

	// maxTokenBody caps how much of a /api/user response body the front buffers
	// while inspecting a token. Real tokens are a few hundred bytes.
	maxTokenBody = 64 << 10
)

// modifyMatchmakerResponse normalizes upstream Impostor HTTP responses for the
// Switch matchmaker client without altering valid upstream behavior:
//
//   - POST /api/user (200 OK): if the Base64-encoded JSON token carries an
//     already-expired or missing Content.ExpiresAt, refresh it to now + tokenTTL
//     in UTC while preserving all other fields and quoting style.
//   - GET /api/filtertags (404 Not Found): Impostor does not implement this
//     endpoint; answer 200 OK with an empty JSON array ("[]") so the client
//     keeps its built-in defaults and records a completed tag refresh. If a
//     newer Impostor serves /api/filtertags itself, its non-404 response passes
//     through unchanged.
func modifyMatchmakerResponse(now func() time.Time) func(*http.Response) error {
	if now == nil {
		now = time.Now
	}
	return func(res *http.Response) error {
		if res == nil || res.Request == nil {
			return nil
		}
		switch {
		case res.Request.Method == http.MethodPost &&
			res.Request.URL.Path == "/api/user" &&
			res.StatusCode == http.StatusOK &&
			res.Header.Get("Content-Encoding") == "":
			return refreshExpiredTokenResponse(res, now().UTC())

		case res.Request.Method == http.MethodGet &&
			res.Request.URL.Path == "/api/filtertags" &&
			res.StatusCode == http.StatusNotFound:
			return emptyFilterTagsResponse(res)
		}
		return nil
	}
}

func emptyFilterTagsResponse(res *http.Response) error {
	if res.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxTokenBody))
		_ = res.Body.Close()
	}
	body := []byte("[]")
	res.StatusCode = http.StatusOK
	res.Status = "200 OK"
	res.Header.Del("Content-Encoding")
	res.Header.Del("Transfer-Encoding")
	res.Header.Set("Content-Type", "application/json; charset=utf-8")
	res.Header.Set("Content-Length", strconv.Itoa(len(body)))
	res.ContentLength = int64(len(body))
	res.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

func refreshExpiredTokenResponse(res *http.Response, now time.Time) error {
	if res.Body == nil {
		return nil
	}
	buf, err := io.ReadAll(io.LimitReader(res.Body, maxTokenBody+1))
	if err != nil {
		return err
	}
	if len(buf) > maxTokenBody {
		// Too large to be a matchmaker token; stream through untouched.
		orig := res.Body
		res.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(buf), orig),
			Closer: orig,
		}
		return nil
	}
	_ = res.Body.Close()

	out, changed := rewriteExpiredTokenBody(buf, now)
	if !changed {
		res.Body = io.NopCloser(bytes.NewReader(buf))
		return nil
	}
	res.Header.Del("Transfer-Encoding")
	res.Header.Set("Content-Length", strconv.Itoa(len(out)))
	res.ContentLength = int64(len(out))
	res.Body = io.NopCloser(bytes.NewReader(out))
	return nil
}

// rewriteExpiredTokenBody rewrites Content.ExpiresAt inside a Base64-encoded
// matchmaker token when it is missing or not after now. It accepts both raw
// Base64 (text/plain) and a JSON-quoted Base64 string (application/json),
// preserving the original framing and all other JSON fields.
func rewriteExpiredTokenBody(raw []byte, now time.Time) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return raw, false
	}

	var (
		b64    string
		quoted bool
	)
	if trimmed[0] == '"' {
		if err := json.Unmarshal(trimmed, &b64); err != nil {
			return raw, false
		}
		quoted = true
	} else {
		b64 = string(trimmed)
	}

	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return raw, false
	}

	var outer map[string]json.RawMessage
	if err := json.Unmarshal(decoded, &outer); err != nil {
		return raw, false
	}
	contentKey, contentRaw, ok := lookupJSONKey(outer, "Content")
	if !ok {
		return raw, false
	}

	var content map[string]json.RawMessage
	if err := json.Unmarshal(contentRaw, &content); err != nil {
		return raw, false
	}

	expKey, expRaw, hasExp := lookupJSONKey(content, "ExpiresAt")
	if hasExp {
		var expStr string
		if err := json.Unmarshal(expRaw, &expStr); err == nil {
			if expTime, ok := parseMatchmakerTime(expStr); ok && expTime.After(now) {
				return raw, false
			}
		}
	} else {
		expKey = "ExpiresAt"
	}

	newExp, err := json.Marshal(now.UTC().Add(tokenTTL).Format(time.RFC3339))
	if err != nil {
		return raw, false
	}
	content[expKey] = newExp

	newContent, err := json.Marshal(content)
	if err != nil {
		return raw, false
	}
	outer[contentKey] = newContent

	reencodedJSON, err := json.Marshal(outer)
	if err != nil {
		return raw, false
	}
	newB64 := base64.StdEncoding.EncodeToString(reencodedJSON)
	if quoted {
		q, err := json.Marshal(newB64)
		if err != nil {
			return raw, false
		}
		return q, true
	}
	return []byte(newB64), true
}

func lookupJSONKey(m map[string]json.RawMessage, want string) (string, json.RawMessage, bool) {
	if v, ok := m[want]; ok {
		return want, v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, want) {
			return k, v, true
		}
	}
	return "", nil, false
}

// parseMatchmakerTime parses ISO-8601 timestamps emitted by .NET
// System.Text.Json (both UTC with zone suffix and DateTimeKind.Unspecified
// without a zone suffix, such as Impostor's "2012-12-21T00:00:00").
func parseMatchmakerTime(s string) (time.Time, bool) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
