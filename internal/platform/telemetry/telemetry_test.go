package telemetry

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOffWithoutKey(t *testing.T) {
	t.Setenv("NEW_RELIC_LICENSE_KEY", "")
	Start("test")()
	var b bytes.Buffer
	if App() != nil || Tee(&b) != &b {
		t.Fatal("New Relic is on without a key")
	}
}

func TestRedact(t *testing.T) {
	got := redact(`Bearer abc.def postgres://u:hunter2@db/x /cb?code=S3CRET&a=1 {"password":"p4ss"}`)
	for _, secret := range []string{"abc.def", "hunter2", "S3CRET", "p4ss"} {
		if strings.Contains(got, secret) {
			t.Fatalf("%s not masked: %s", secret, got)
		}
	}
}

// NEW_RELIC_ENABLED=false keeps the agent offline.
func TestOnKeepsOutputAndResponses(t *testing.T) {
	t.Setenv("NEW_RELIC_LICENSE_KEY", strings.Repeat("0", 40))
	t.Setenv("NEW_RELIC_ENABLED", "false")
	stop := Start("test")
	defer func() { stop(); app = nil }()
	if App() == nil {
		t.Fatal("agent did not start")
	}
	var b bytes.Buffer
	if _, err := Tee(&b).Write([]byte("line token\n")); err != nil || b.String() != "line token\n" {
		t.Fatalf("local output changed: %q %v", b.String(), err)
	}
	h := HTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("body"))
	}), func(*http.Request) string { return "/x/{id}" })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/x/1", nil))
	if w.Code != http.StatusTeapot || w.Body.String() != "body" {
		t.Fatalf("response changed: %d %q", w.Code, w.Body.String())
	}
}
