package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/game"
)

const testAdminToken = "wp02-test-admin-token"

func int64String(n int) string { return fmt.Sprintf("%d", n) }

func testGame() *game.Server {
	gs := game.NewServer()
	gs.DebugFlattenWorld()
	return gs
}

func authedRouter(gs *game.Server) http.Handler {
	return NewRouterWithConfig(gs, Config{Addr: DefaultListenAddr, AdminToken: testAdminToken})
}

// rawReq builds a request without auth so tests control headers explicitly.
func rawReq(method, path, body string) *http.Request {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// signedReq is rawReq plus the configured bearer token.
func signedReq(method, path, body string) *http.Request {
	req := rawReq(method, path, body)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	return req
}

func decodeError(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("error body is not json: %v %q", err, string(body))
	}
	if payload.Error == "" {
		t.Fatalf("error body missing message: %q", string(body))
	}
	return payload.Error
}

func TestHealthz(t *testing.T) {
	h := NewRouter(testGame())
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusOK || string(res.Body.Bytes()) != "ok\n" {
		t.Fatalf("healthz: %d %q", res.Code, res.Body.String())
	}
}

func TestDefaultConfig(t *testing.T) {
	t.Setenv("AIMUD_HTTP_ADDR", "")
	t.Setenv("AIMUD_ADMIN_TOKEN", "")
	cfg := DefaultConfig()
	if cfg.Addr != "127.0.0.1:8081" {
		t.Fatalf("default addr = %q, want 127.0.0.1:8081", cfg.Addr)
	}
	if cfg.AdminToken != "" {
		t.Fatalf("default token = %q, want empty", cfg.AdminToken)
	}

	t.Setenv("AIMUD_HTTP_ADDR", " 127.0.0.1:9090 ")
	t.Setenv("AIMUD_ADMIN_TOKEN", "  env-secret-token  ")
	cfg = DefaultConfig()
	if cfg.Addr != "127.0.0.1:9090" {
		t.Fatalf("env addr = %q, want 127.0.0.1:9090", cfg.Addr)
	}
	if cfg.AdminToken != "env-secret-token" {
		t.Fatalf("env token = %q, want trimmed env-secret-token", cfg.AdminToken)
	}
}

func TestHealthzStaysOpenWithoutToken(t *testing.T) {
	h := NewRouterWithConfig(testGame(), Config{Addr: DefaultListenAddr})
	for _, auth := range []string{"", "Bearer anything", "Basic dXNlcjpwYXNz"} {
		t.Run("auth="+auth, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != http.StatusOK || res.Body.String() != "ok\n" {
				t.Fatalf("healthz: %d %q", res.Code, res.Body.String())
			}
		})
	}
}

func TestAPIRequiresBearerToken(t *testing.T) {
	h := authedRouter(testGame())
	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"get world", http.MethodGet, "/api/world", ""},
		{"get enemies", http.MethodGet, "/api/world/enemies", ""},
		{"get objects", http.MethodGet, "/api/world/objects", ""},
		{"post spawn", http.MethodPost, "/api/world/enemies", `{"count":1,"level":1}`},
		{"post announce", http.MethodPost, "/api/world/announce", `{"text":"hi"}`},
		{"post objects", http.MethodPost, "/api/world/objects", `{"kind":"enemy_group","name":"x"}`},
		{"post terrain", http.MethodPost, "/api/world/terrain", `{"tiles":[{"x":1,"y":1,"g":"."}]}`},
		{"patch object", http.MethodPatch, "/api/world/objects/1", `{"radius":2}`},
		{"delete enemy", http.MethodDelete, "/api/world/enemies/1", ""},
		{"delete object", http.MethodDelete, "/api/world/objects/1", ""},
	}
	authCases := []struct {
		name  string
		value string
		set   bool
	}{
		{"missing", "", false},
		{"wrong token", "Bearer not-the-token", true},
		{"empty bearer", "Bearer ", true},
		{"wrong scheme", "Basic " + testAdminToken, true},
		{"token scheme", "Token " + testAdminToken, true},
		{"bare token", testAdminToken, true},
	}
	for _, tc := range cases {
		for _, ac := range authCases {
			t.Run(tc.name+"/"+ac.name, func(t *testing.T) {
				req := rawReq(tc.method, tc.path, tc.body)
				if ac.set {
					req.Header.Set("Authorization", ac.value)
				}
				res := httptest.NewRecorder()
				h.ServeHTTP(res, req)
				if res.Code != http.StatusUnauthorized {
					t.Fatalf("%s %s auth=%s: got %d, want 401 (%q)", tc.method, tc.path, ac.name, res.Code, res.Body.String())
				}
				if ct := res.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
					t.Fatalf("401 content-type = %q, want application/json", ct)
				}
				decodeError(t, res.Body.Bytes())
			})
		}
	}
}

func TestAPIFailsClosedWithoutToken(t *testing.T) {
	configs := []struct {
		name string
		cfg  Config
	}{
		{"unset", Config{Addr: DefaultListenAddr}},
		{"whitespace", Config{Addr: DefaultListenAddr, AdminToken: " \t\n "}},
	}
	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"get world", http.MethodGet, "/api/world", ""},
		{"post spawn", http.MethodPost, "/api/world/enemies", `{"count":1,"level":1}`},
		{"post announce", http.MethodPost, "/api/world/announce", `{"text":"hi"}`},
		{"patch object", http.MethodPatch, "/api/world/objects/1", `{"radius":2}`},
		{"delete enemy", http.MethodDelete, "/api/world/enemies/1", ""},
		{"delete object", http.MethodDelete, "/api/world/objects/1", ""},
	}
	for _, cc := range configs {
		h := NewRouterWithConfig(testGame(), cc.cfg)
		for _, tc := range cases {
			for _, auth := range []string{"", "Bearer anything"} {
				t.Run(cc.name+"/"+tc.name+"/auth="+auth, func(t *testing.T) {
					req := rawReq(tc.method, tc.path, tc.body)
					if auth != "" {
						req.Header.Set("Authorization", auth)
					}
					res := httptest.NewRecorder()
					h.ServeHTTP(res, req)
					if res.Code != http.StatusServiceUnavailable {
						t.Fatalf("%s %s: got %d, want 503 (%q)", tc.method, tc.path, res.Code, res.Body.String())
					}
					decodeError(t, res.Body.Bytes())
				})
			}
		}
	}
}

func TestValidTokenWorks(t *testing.T) {
	h := authedRouter(testGame())
	for _, header := range []string{
		"Bearer " + testAdminToken,
		"bearer " + testAdminToken,
	} {
		t.Run(header, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/world", nil)
			req.Header.Set("Authorization", header)
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != http.StatusOK {
				t.Fatalf("GET /api/world: %d %q", res.Code, res.Body.String())
			}
			var sum game.WorldSummary
			if err := json.Unmarshal(res.Body.Bytes(), &sum); err != nil || sum.W <= 0 {
				t.Fatalf("summary body: %v %q", err, res.Body.String())
			}
		})
	}
}

func TestNilGameServerFailsClosed(t *testing.T) {
	h := NewRouterWithConfig(nil, Config{Addr: DefaultListenAddr, AdminToken: testAdminToken})
	req := httptest.NewRequest(http.MethodGet, "/api/world", nil)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil game server /api/world: %d, want 503", res.Code)
	}
	res = httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("nil game server /healthz: %d, want 200", res.Code)
	}
}

func TestRequestHardening(t *testing.T) {
	h := authedRouter(testGame())

	t.Run("content-type required on mutations", func(t *testing.T) {
		cases := []struct {
			name string
			path string
		}{
			{"spawn", "/api/world/enemies"},
			{"announce", "/api/world/announce"},
			{"objects", "/api/world/objects"},
			{"patch", "/api/world/objects/1"},
			{"terrain", "/api/world/terrain"},
		}
		for _, tc := range cases {
			method := http.MethodPost
			if tc.name == "patch" {
				method = http.MethodPatch
			}
			for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
				t.Run(tc.name+"/ct="+ct, func(t *testing.T) {
					req := httptest.NewRequest(method, tc.path, strings.NewReader(`{}`))
					req.Header.Set("Authorization", "Bearer "+testAdminToken)
					if ct != "" {
						req.Header.Set("Content-Type", ct)
					}
					res := httptest.NewRecorder()
					h.ServeHTTP(res, req)
					if res.Code != http.StatusUnsupportedMediaType {
						t.Fatalf("%s %s ct=%q: got %d, want 415 (%q)", method, tc.path, ct, res.Code, res.Body.String())
					}
					decodeError(t, res.Body.Bytes())
				})
			}
		}
	})

	bodyCases := []struct {
		name        string
		contentType string
		body        string
		want        int
	}{
		{"charset accepted", "application/json; charset=utf-8", `{"text":"hi"}`, http.StatusAccepted},
		{"malformed", "application/json", `{"text":`, http.StatusBadRequest},
		{"empty", "application/json", ``, http.StatusBadRequest},
		{"whitespace only", "application/json", " \n\t ", http.StatusBadRequest},
		{"trailing junk", "application/json", `{"text":"hi"}{}`, http.StatusBadRequest},
		{"wrong json shape", "application/json", `[]`, http.StatusBadRequest},
		{"oversized", "application/json", `{"text":"` + strings.Repeat("a", maxRequestBodyBytes) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range bodyCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/world/announce", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+testAdminToken)
			req.Header.Set("Content-Type", tc.contentType)
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != tc.want {
				t.Fatalf("status = %d, want %d (%q)", res.Code, tc.want, res.Body.String())
			}
			if tc.want >= 400 {
				decodeError(t, res.Body.Bytes())
			}
		})
	}
}

func TestStrictPathIDs(t *testing.T) {
	if id, err := pathID("42"); err != nil || id != 42 {
		t.Fatalf("pathID(42) = %d, %v", id, err)
	}
	if id, err := pathID64("42"); err != nil || id != 42 {
		t.Fatalf("pathID64(42) = %d, %v", id, err)
	}
	for _, bad := range []string{"42abc", "abc", "1.5", "", " 42", "42 ", "42/—"} {
		if _, err := pathID(bad); err == nil {
			t.Fatalf("pathID(%q) accepted", bad)
		}
		if _, err := pathID64(bad); err == nil {
			t.Fatalf("pathID64(%q) accepted", bad)
		}
	}

	h := authedRouter(testGame())
	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"delete enemy trailing junk", http.MethodDelete, "/api/world/enemies/42abc", ""},
		{"delete object trailing junk", http.MethodDelete, "/api/world/objects/42abc", ""},
		{"patch object trailing junk", http.MethodPatch, "/api/world/objects/42abc", `{}`},
		{"delete object overflow", http.MethodDelete, "/api/world/objects/999999999999999999999999", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := httptest.NewRecorder()
			h.ServeHTTP(res, signedReq(tc.method, tc.path, tc.body))
			if res.Code != http.StatusBadRequest {
				t.Fatalf("%s %s: got %d, want 400 (%q)", tc.method, tc.path, res.Code, res.Body.String())
			}
			decodeError(t, res.Body.Bytes())
		})
	}
}

func TestServerHardening(t *testing.T) {
	srv := newServer(Config{Addr: "127.0.0.1:9999", AdminToken: testAdminToken}, testGame())
	if srv.Addr != "127.0.0.1:9999" {
		t.Fatalf("Addr = %q", srv.Addr)
	}
	if srv.Handler == nil {
		t.Fatal("Handler is nil")
	}
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("timeouts not all set: header=%v read=%v write=%v idle=%v",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
	if srv.MaxHeaderBytes <= 0 {
		t.Fatalf("MaxHeaderBytes = %d", srv.MaxHeaderBytes)
	}
}

func TestRequestLoggingOmitsToken(t *testing.T) {
	old := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	h := authedRouter(testGame())
	for _, token := range []string{testAdminToken, "wrong-secret-token"} {
		req := httptest.NewRequest(http.MethodGet, "/api/world", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
	}

	logged := buf.String()
	for _, want := range []string{"method=GET", "path=/api/world", "status=200", "status=401"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log missing %q: %q", want, logged)
		}
	}
	if strings.Contains(logged, testAdminToken) || strings.Contains(logged, "wrong-secret-token") {
		t.Fatalf("request log leaked a token: %q", logged)
	}
}

func TestWorldSummaryEndpoint(t *testing.T) {
	h := authedRouter(testGame())
	res := httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodGet, "/api/world", ""))
	if res.Code != http.StatusOK {
		t.Fatalf("/api/world: %d", res.Code)
	}
	var sum game.WorldSummary
	if err := json.Unmarshal(res.Body.Bytes(), &sum); err != nil {
		t.Fatalf("body not json: %v %q", err, res.Body.String())
	}
	if sum.W <= 0 || sum.H <= 0 {
		t.Fatalf("summary dims empty: %+v", sum)
	}
	if sum.Version == 0 {
		t.Fatal("summary version zero")
	}
}

func TestSpawnAndDespawnViaHTTP(t *testing.T) {
	gs := testGame()
	h := authedRouter(gs)

	// spawn with an explicit anchor
	body := `{"name":"squatters","count":2,"level":1,"x":11,"y":11}`
	res := httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodPost, "/api/world/enemies", body))
	if res.Code != http.StatusCreated {
		t.Fatalf("spawn: %d %q", res.Code, res.Body.String())
	}
	var e game.Enemy
	if err := json.Unmarshal(res.Body.Bytes(), &e); err != nil {
		t.Fatalf("created body: %v", err)
	}
	if e.ID <= 0 || e.X != 11 || e.Y != 11 || e.Name != "squatters" {
		t.Fatalf("created group wrong: %+v", e)
	}

	// readback lists it
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodGet, "/api/world/enemies", ""))
	var rows []game.EnemySummary
	if err := json.Unmarshal(res.Body.Bytes(), &rows); err != nil || len(rows) == 0 {
		t.Fatalf("enemies readback: %v %q", err, res.Body.String())
	}

	// bad payload → 400 with an error field
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodPost, "/api/world/enemies", `{"count":-3}`))
	if res.Code != http.StatusBadRequest {
		t.Fatalf("bad spawn should be 400, got %d", res.Code)
	}

	// unknown id → 404
	res = httptest.NewRecorder()
	req := signedReq(http.MethodDelete, "/api/world/enemies/"+int64String(e.ID+99999), "")
	h.ServeHTTP(res, req)
	if res.Code != http.StatusNotFound {
		t.Fatalf("unknown despawn should be 404, got %d", res.Code)
	}

	// despawn the real one → 204
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodDelete, "/api/world/enemies/"+int64String(e.ID), ""))
	if res.Code != http.StatusNoContent {
		t.Fatalf("despawn: %d", res.Code)
	}
	rows = gs.Enemies()
	for _, row := range rows {
		if row.ID == e.ID {
			t.Fatal("group still live after despawn")
		}
	}
}

func TestAnnounceEndpoint(t *testing.T) {
	h := authedRouter(testGame())
	res := httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodPost, "/api/world/announce", `{"text":"the sky opens"}`))
	if res.Code != http.StatusAccepted {
		t.Fatalf("announce: %d %q", res.Code, res.Body.String())
	}
}

func TestObjectToolRoutes(t *testing.T) {
	gs := testGame()
	h := authedRouter(gs)

	// place: enemy group with an anchored spot
	res := httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodPost, "/api/world/objects",
		`{"kind":"enemy_group","name":"orchard wolves","x":10,"y":10,"data":{"count":2,"level":1}}`))
	if res.Code != http.StatusCreated {
		t.Fatalf("place: %d %q", res.Code, res.Body.String())
	}
	var obj game.ObjectSummary
	if err := json.Unmarshal(res.Body.Bytes(), &obj); err != nil || obj.ID == 0 {
		t.Fatalf("place readback: %v %q", err, res.Body.String())
	}
	if obj.X != 10 || obj.Y != 10 {
		t.Fatalf("anchor not honored: %+v", obj)
	}

	// readback by kind
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodGet, "/api/world/objects?kind=enemy_group", ""))
	rows := []game.ObjectSummary{}
	if err := json.Unmarshal(res.Body.Bytes(), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("objects readback: %v %q", err, res.Body.String())
	}

	// bad kind → 400
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodPost, "/api/world/objects",
		`{"kind":"castle","name":"x"}`))
	if res.Code != http.StatusBadRequest {
		t.Fatalf("bad kind: %d", res.Code)
	}

	// water/out-of-bounds anchor → 400
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodPost, "/api/world/objects",
		`{"kind":"merchant","name":"x","x":99999,"y":99999}`))
	if res.Code != http.StatusBadRequest {
		t.Fatalf("bad anchor: %d", res.Code)
	}

	// patch unknown id → 404
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodPatch, "/api/world/objects/424242",
		`{"radius":3}`))
	if res.Code != http.StatusNotFound {
		t.Fatalf("unknown patch: %d", res.Code)
	}

	// terrain edit through its verb route
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodPost, "/api/world/terrain",
		`{"name":"marker fence","tiles":[{"x":11,"y":11,"g":"T"}]}`))
	if res.Code != http.StatusCreated {
		t.Fatalf("terrain edit: %d %q", res.Code, res.Body.String())
	}
	var edit game.ObjectSummary
	if err := json.Unmarshal(res.Body.Bytes(), &edit); err != nil || edit.ID == 0 {
		t.Fatalf("edit readback: %v", err)
	}

	// empty tiles list → 400
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodPost, "/api/world/terrain", `{}`))
	if res.Code != http.StatusBadRequest {
		t.Fatalf("empty edit: %d", res.Code)
	}

	// remove the placed group → 204, then gone (and 404 again)
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodDelete, "/api/world/objects/"+strconv.FormatInt(obj.ID, 10), ""))
	if res.Code != http.StatusNoContent {
		t.Fatalf("remove: %d", res.Code)
	}
	res = httptest.NewRecorder()
	h.ServeHTTP(res, signedReq(http.MethodDelete, "/api/world/objects/"+strconv.FormatInt(obj.ID, 10), ""))
	if res.Code != http.StatusNotFound {
		t.Fatalf("double remove: %d", res.Code)
	}
}
