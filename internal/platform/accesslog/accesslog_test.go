package accesslog

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOneLinePerRequest(t *testing.T) {
	var out bytes.Buffer
	mux := http.NewServeMux()
	mux.HandleFunc("GET /things/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	h := Handler(New(&out), Routes(mux))

	serve := func(target string) map[string]any {
		t.Helper()
		out.Reset()
		r := httptest.NewRequest(http.MethodGet, target, strings.NewReader("body-secret"))
		r.Header.Set("Authorization", "Bearer header-secret")
		r.Header.Set("X-Request-Id", "req-1")
		h.ServeHTTP(httptest.NewRecorder(), r)
		if out.Len() == 0 {
			return nil
		}
		if strings.Count(out.String(), "\n") != 1 || strings.Contains(out.String(), "secret") {
			t.Fatalf("unexpected output: %s", out.String())
		}
		var line map[string]any
		if err := json.Unmarshal(out.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		return line
	}

	line := serve("/things/id-secret?token=query-secret")
	if line["method"] != "GET" || line["route"] != "/things/{id}" || line["status"] != float64(418) ||
		line["request_id"] != "req-1" || line["duration_ms"] == nil {
		t.Errorf("matched: %v", line)
	}
	if line := serve("/nothing/path-secret"); line["route"] != "unmatched" || line["status"] != float64(404) {
		t.Errorf("unmatched: %v", line)
	}
	if line := serve("/healthz"); line != nil {
		t.Errorf("health check logged: %v", line)
	}
}
