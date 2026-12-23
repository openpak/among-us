package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"openpak/among-us/internal/routing"
)

func encodeTestToken(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func decodeTestToken(t *testing.T, raw string, quoted bool) map[string]any {
	t.Helper()
	b64 := strings.TrimSpace(raw)
	if quoted {
		var unquoted string
		if err := json.Unmarshal([]byte(b64), &unquoted); err != nil {
			t.Fatalf("expected JSON-quoted base64, got %q: %v", raw, err)
		}
		b64 = unquoted
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64 decode failed for %q: %v", b64, err)
	}
	var out map[string]any
	if err := json.Unmarshal(decoded, &out); err != nil {
		t.Fatalf("json unmarshal failed for %q: %v", string(decoded), err)
	}
	return out
}

func TestTokenExpiryNormalization(t *testing.T) {
	fixedNow := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	wantExp := fixedNow.Add(tokenTTL).Format(time.RFC3339)

	t.Run("impostor expired raw text/plain token is refreshed", func(t *testing.T) {
		expired := encodeTestToken(t, map[string]any{
			"Content": map[string]any{
				"Puid":          "puid-abc",
				"ClientVersion": 50663350,
				"ExpiresAt":     "2012-12-21T00:00:00",
			},
			"Hash": "impostor_was_here",
		})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, expired)
		}))
		defer upstream.Close()

		u, _ := url.Parse(upstream.URL)
		proxy := newProxy(u)
		proxy.ModifyResponse = modifyMatchmakerResponse(func() time.Time { return fixedNow })
		srv := httptest.NewServer(front(proxy, nil))
		defer srv.Close()

		res, err := http.Post(srv.URL+"/api/user", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)

		if res.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", res.StatusCode)
		}
		if res.ContentLength != int64(len(body)) {
			t.Errorf("Content-Length = %d, want %d", res.ContentLength, len(body))
		}
		tok := decodeTestToken(t, string(body), false)
		if tok["Hash"] != "impostor_was_here" {
			t.Errorf("Hash = %v, want impostor_was_here", tok["Hash"])
		}
		content := tok["Content"].(map[string]any)
		if content["Puid"] != "puid-abc" {
			t.Errorf("Puid = %v, want puid-abc", content["Puid"])
		}
		if int(content["ClientVersion"].(float64)) != 50663350 {
			t.Errorf("ClientVersion = %v, want 50663350", content["ClientVersion"])
		}
		if content["ExpiresAt"] != wantExp {
			t.Errorf("ExpiresAt = %v, want %s", content["ExpiresAt"], wantExp)
		}
	})

	t.Run("json quoted expired token preserves quoting", func(t *testing.T) {
		expired := encodeTestToken(t, map[string]any{
			"Content": map[string]any{
				"Puid":          "puid-quoted",
				"ClientVersion": 50663350,
				"ExpiresAt":     "2012-12-21T00:00:00Z",
			},
			"Hash": "sig",
		})
		quoted, _ := json.Marshal(expired)
		out, changed := rewriteExpiredTokenBody(quoted, fixedNow)
		if !changed {
			t.Fatal("expected token rewrite")
		}
		tok := decodeTestToken(t, string(out), true)
		content := tok["Content"].(map[string]any)
		if content["ExpiresAt"] != wantExp {
			t.Errorf("ExpiresAt = %v, want %s", content["ExpiresAt"], wantExp)
		}
	})

	t.Run("missing ExpiresAt is populated", func(t *testing.T) {
		missing := encodeTestToken(t, map[string]any{
			"Content": map[string]any{
				"Puid":          "puid-no-exp",
				"ClientVersion": 50663350,
			},
			"Hash": "sig",
		})
		out, changed := rewriteExpiredTokenBody([]byte(missing), fixedNow)
		if !changed {
			t.Fatal("expected token rewrite when ExpiresAt is absent")
		}
		tok := decodeTestToken(t, string(out), false)
		content := tok["Content"].(map[string]any)
		if content["ExpiresAt"] != wantExp {
			t.Errorf("ExpiresAt = %v, want %s", content["ExpiresAt"], wantExp)
		}
	})

	t.Run("already valid future token is left unchanged", func(t *testing.T) {
		future := encodeTestToken(t, map[string]any{
			"Content": map[string]any{
				"Puid":          "puid-valid",
				"ClientVersion": 50663350,
				"ExpiresAt":     "2026-12-24T00:00:00Z",
			},
			"Hash": "real-sig",
		})
		out, changed := rewriteExpiredTokenBody([]byte(future), fixedNow)
		if changed {
			t.Errorf("expected no rewrite for future token, got %q", string(out))
		}
		if string(out) != future {
			t.Errorf("body changed: got %q, want %q", string(out), future)
		}
	})

	t.Run("non-token non-200 compressed and oversized responses pass through untouched", func(t *testing.T) {
		if out, changed := rewriteExpiredTokenBody([]byte("not-base64!!!"), fixedNow); changed || string(out) != "not-base64!!!" {
			t.Errorf("non-base64 modified: changed=%v out=%q", changed, string(out))
		}
		if out, changed := rewriteExpiredTokenBody([]byte(base64.StdEncoding.EncodeToString([]byte(`{"other":1}`))), fixedNow); changed {
			t.Errorf("non-token JSON modified: out=%q", string(out))
		}

		oversized := bytes.Repeat([]byte("A"), maxTokenBody+128)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Header.Get("X-Mode") {
			case "400":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, "bad")
			case "gzip":
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = io.WriteString(w, "fake-gzip-bytes")
			case "big":
				_, _ = w.Write(oversized)
			}
		}))
		defer upstream.Close()
		u, _ := url.Parse(upstream.URL)
		srv := httptest.NewServer(front(newProxy(u), nil))
		defer srv.Close()

		for _, tc := range []struct {
			mode   string
			hdr    map[string]string
			status int
			want   []byte
		}{
			{"400", nil, http.StatusBadRequest, []byte("bad")},
			{"gzip", map[string]string{"Accept-Encoding": "gzip"}, http.StatusOK, []byte("fake-gzip-bytes")},
			{"big", nil, http.StatusOK, oversized},
		} {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/user", nil)
			req.Header.Set("X-Mode", tc.mode)
			for k, v := range tc.hdr {
				req.Header.Set(k, v)
			}
			// Disable automatic decompression so we observe the raw gzip header & bytes.
			tr := &http.Transport{DisableCompression: true}
			res, err := tr.RoundTrip(req)
			tr.CloseIdleConnections()
			if err != nil {
				t.Fatalf("%s: %v", tc.mode, err)
			}
			got, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != tc.status || !bytes.Equal(got, tc.want) {
				t.Errorf("%s: status=%d len=%d, want status=%d len=%d", tc.mode, res.StatusCode, len(got), tc.status, len(tc.want))
			}
		}
	})
}

func TestFilterTagsAndFiltersEndpoints(t *testing.T) {
	t.Run("GET /api/filtertags converts upstream 404 into 200 empty JSON array", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/filters":
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				_, _ = io.WriteString(w, `{"filters":["Tags","NumImposters"]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()
		u, _ := url.Parse(upstream.URL)
		srv := httptest.NewServer(front(newProxy(u), nil))
		defer srv.Close()

		res, err := http.Get(srv.URL + "/api/filtertags?lang=1")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/filtertags status = %d, want 200", res.StatusCode)
		}
		if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		if string(body) != "[]" {
			t.Errorf("body = %q, want []", string(body))
		}

		// Non-GET /api/filtertags stays 404.
		resPost, err := http.Post(srv.URL+"/api/filtertags", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		resPost.Body.Close()
		if resPost.StatusCode != http.StatusNotFound {
			t.Errorf("POST /api/filtertags status = %d, want 404", resPost.StatusCode)
		}

		// GET /api/filters passes straight through.
		resFilters, err := http.Get(srv.URL + "/api/filters")
		if err != nil {
			t.Fatal(err)
		}
		fbody, _ := io.ReadAll(resFilters.Body)
		resFilters.Body.Close()
		if resFilters.StatusCode != http.StatusOK || string(fbody) != `{"filters":["Tags","NumImposters"]}` {
			t.Errorf("GET /api/filters = %d %q", resFilters.StatusCode, string(fbody))
		}
	})

	t.Run("GET /api/filtertags passes through non-404 from newer Impostor", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, `["beginner","casual"]`)
		}))
		defer upstream.Close()
		u, _ := url.Parse(upstream.URL)
		srv := httptest.NewServer(front(newProxy(u), nil))
		defer srv.Close()

		res, err := http.Get(srv.URL + "/api/filtertags?lang=1")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || string(body) != `["beginner","casual"]` {
			t.Errorf("got %d %q, want 200 [\"beginner\",\"casual\"]", res.StatusCode, string(body))
		}
	})
}

func TestFilteredListAndTargetServerWithFederation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method == http.MethodGet && r.URL.Path == "/api/games/filtered" {
			_, _ = io.WriteString(w, `{"Games":[],"Metadata":{"AllGamesCount":0,"MatchingGamesCount":0}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)

	rt := routerFor(t, []routing.Node{
		{ID: "us-1", Region: "us-east", Services: map[string]string{"impostor": "203.0.113.7:22603"}},
	})
	srv := httptest.NewServer(front(newProxy(u), rt))
	defer srv.Close()

	// GET /api/games/filtered must fall through to Impostor even with federation enabled.
	gotList := do(t, srv.URL, http.MethodGet, "matchmaker.among.us", "/api/games/filtered?filter=%7B%7D", "", nil)
	if gotList.status != http.StatusOK || !strings.Contains(gotList.body, `"AllGamesCount":0`) {
		t.Errorf("GET /api/games/filtered = %+v", gotList)
	}

	// PUT /api/games?targetServer=12345 still routes to the region node.
	gotHost := do(t, srv.URL, http.MethodPut, "matchmaker.among.us", "/api/games?targetServer=12345", "", nil)
	if gotHost.status != http.StatusOK || gotHost.body != `{"Ip":124846283,"Port":22603}` {
		t.Errorf("PUT /api/games?targetServer = %+v", gotHost)
	}
}

func TestMatchmakerNormalizationConcurrentAndPrivate(t *testing.T) {
	var out syncBuf
	prev := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(prev)

	const (
		puid   = "puid-sensitive-998877"
		user   = "SecretCrewmate"
		bearer = "eos-bearer-secret-token"
	)
	expired := encodeTestToken(t, map[string]any{
		"Content": map[string]any{
			"Puid":          puid,
			"ClientVersion": 50663350,
			"ExpiresAt":     "2012-12-21T00:00:00",
		},
		"Hash": "impostor_was_here",
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, expired)
		case "/api/filters":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, `{"filters":["Tags","NumImposters"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	srv := httptest.NewServer(front(newProxy(u), nil))
	defer srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/user", strings.NewReader(`{"Puid":"`+puid+`","Username":"`+user+`","ClientVersion":50663350,"Language":1}`))
			req.Header.Set("Authorization", "Bearer "+bearer)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("POST /api/user: %v", err)
				return
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Errorf("POST /api/user status = %d", res.StatusCode)
				return
			}
			tok := decodeTestToken(t, string(body), false)
			expStr, _ := tok["Content"].(map[string]any)["ExpiresAt"].(string)
			expTime, ok := parseMatchmakerTime(expStr)
			if !ok || !expTime.After(time.Now().UTC()) {
				t.Errorf("POST /api/user returned non-future ExpiresAt %q", expStr)
			}
		}()
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/filtertags?lang=1", nil)
			req.Header.Set("Authorization", "Bearer "+bearer)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("GET /api/filtertags: %v", err)
				return
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusOK || string(body) != "[]" {
				t.Errorf("GET /api/filtertags = %d %q", res.StatusCode, string(body))
			}
		}()
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/filters", nil)
			req.Header.Set("Authorization", "Bearer "+bearer)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("GET /api/filters: %v", err)
				return
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Errorf("GET /api/filters status = %d", res.StatusCode)
			}
		}()
	}
	wg.Wait()

	logs := out.String()
	for _, want := range []string{"known POST /api/user", "known GET /api/filtertags", "known GET /api/filters"} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected log line %q not found in:\n%s", want, logs)
		}
	}
	for _, secret := range []string{puid, user, bearer, expired, "lang=1"} {
		if strings.Contains(logs, secret) {
			t.Errorf("log leaked %q:\n%s", secret, logs)
		}
	}
}
