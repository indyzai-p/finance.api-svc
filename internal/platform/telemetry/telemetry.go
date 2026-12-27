// Package telemetry reports to New Relic when NEW_RELIC_LICENSE_KEY is set, and does nothing otherwise.
package telemetry

import (
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/newrelic/go-agent/v3/newrelic"
)

// app is set once by Start, before anything serves; nil means New Relic is off.
var app *newrelic.Application

// Start starts the agent under the service name and forwards the standard logger (and so slog's default).
// NEW_RELIC_APP_NAME and the other NEW_RELIC_* variables override the defaults. A key the agent rejects is
// logged and the service runs without it. stop sends what is still buffered.
func Start(name string) (stop func()) {
	if strings.TrimSpace(os.Getenv("NEW_RELIC_LICENSE_KEY")) == "" {
		return func() {}
	}
	a, err := newrelic.NewApplication(
		newrelic.ConfigAppName(name),
		newrelic.ConfigAppLogForwardingEnabled(true),
		newrelic.ConfigFromEnvironment(),
	)
	if err != nil {
		log.Printf("new relic is off: %v", err)
		return func() {}
	}
	app = a
	log.SetOutput(Tee(os.Stderr))
	return func() { a.Shutdown(5 * time.Second) }
}

// App is the New Relic application for integrations; nil when off (they accept nil).
func App() *newrelic.Application { return app }

// Tee returns w, also forwarding every line written to it to New Relic when on.
func Tee(w io.Writer) io.Writer {
	if app == nil {
		return w
	}
	return tee{w}
}

type tee struct{ w io.Writer }

func (t tee) Write(p []byte) (int, error) {
	app.RecordLog(newrelic.LogData{Message: redact(strings.TrimRight(string(p), "\n"))})
	return t.w.Write(p)
}

var masks = []struct {
	pattern *regexp.Regexp
	with    string
}{
	{regexp.MustCompile(`eyJ[\w-]+\.[\w-]+\.[\w-]*`), "[REDACTED]"},
	{regexp.MustCompile(`([Bb]earer\s+)[\w.~+/=-]+`), "${1}[REDACTED]"},
	{regexp.MustCompile(`(://[^/\s:@"]*:)[^/\s@"]+@`), "${1}[REDACTED]@"},
	{regexp.MustCompile(`([?&](?:token|access_token|refresh_token|id_token|code|password|secret|client_secret|api_key|invite)=)[^&\s"]+`), "${1}[REDACTED]"},
	{regexp.MustCompile(`("(?:token|access_token|refresh_token|id_token|password|secret|client_secret|api_key)"\s*:\s*")[^"]*"`), `${1}[REDACTED]"`},
}

// redact masks common credential shapes before a line leaves the machine. It is a safety net, not a licence
// to log secrets.
func redact(s string) string {
	for _, m := range masks {
		s = m.pattern.ReplaceAllString(s, m.with)
	}
	return s
}

// HTTP traces each request as a transaction named "METHOD route". route returns the matched pattern once next
// has served; the URL, headers and bodies are never sent. Successful health probes are ignored.
func HTTP(next http.Handler, route func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if app == nil {
			next.ServeHTTP(w, r)
			return
		}
		txn := app.StartTransaction(r.Method + " unmatched")
		out := &response{ResponseWriter: w}
		r = r.WithContext(newrelic.NewContext(r.Context(), txn))
		completed := false
		defer func() {
			status := out.status
			if status == 0 {
				status = http.StatusOK
				if !completed { // the handler panicked before answering
					status = http.StatusInternalServerError
				}
			}
			path := route(r)
			if status < 400 && (strings.HasSuffix(path, "/healthz") || strings.HasSuffix(path, "/health")) {
				txn.Ignore()
			}
			txn.SetName(r.Method + " " + path)
			txn.SetWebRequest(newrelic.WebRequest{Method: r.Method, URL: &url.URL{Path: path}, Transport: newrelic.TransportHTTP})
			txn.SetWebResponse(nil).WriteHeader(status)
			txn.End()
		}()
		next.ServeHTTP(out, r)
		completed = true
	})
}

type response struct {
	http.ResponseWriter
	status int
}

func (w *response) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *response) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *response) WriteHeader(status int) {
	if w.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *response) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(body)
}
