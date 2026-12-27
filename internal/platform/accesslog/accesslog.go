// Package accesslog writes one JSON line per HTTP request: method, route pattern, status, duration and
// request id. It never logs the URL, headers or bodies, which can carry ids, tokens or personal data.
package accesslog

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

type routeKey struct{}

// health lists the probe routes: a successful probe is logged at debug level only, so not by default.
var health = map[string]bool{"/healthz": true}

var requestID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// New returns the JSON logger the services write access lines with.
func New(w io.Writer) *slog.Logger { return slog.New(slog.NewJSONHandler(w, nil)) }

// Handler logs each request served by next. Wrap the outermost handler with it, and every ServeMux with
// Routes so that the line names the matched route.
func Handler(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		route := "unmatched"
		out := &response{ResponseWriter: w}
		completed := false
		defer func() {
			status := out.status
			if status == 0 {
				status = http.StatusOK
				if !completed { // the handler panicked before answering
					status = http.StatusInternalServerError
				}
			}
			level := slog.LevelInfo
			switch {
			case health[route] && status < 400:
				level = slog.LevelDebug
			case status >= 500:
				level = slog.LevelError
			}
			attrs := []slog.Attr{
				slog.String("method", r.Method),
				slog.String("route", route),
				slog.Int("status", status),
				slog.Float64("duration_ms", float64(time.Since(started).Microseconds())/1000),
			}
			if id := r.Header.Get("X-Request-Id"); requestID.MatchString(id) {
				attrs = append(attrs, slog.String("request_id", id))
			}
			log.LogAttrs(context.Background(), level, "http request", attrs...)
		}()
		next.ServeHTTP(out, r.WithContext(context.WithValue(r.Context(), routeKey{}, &route)))
		completed = true
	})
}

// Routes reports the pattern mux matched to the surrounding Handler.
func Routes(mux http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			route, ok := r.Context().Value(routeKey{}).(*string)
			if !ok || r.Pattern == "" {
				return
			}
			// The pattern is "[METHOD ]/path"; the method is logged on its own.
			*route = r.Pattern[strings.IndexByte(r.Pattern, ' ')+1:]
		}()
		mux.ServeHTTP(w, r)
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

// Route is the pattern matched for r so far, or "unmatched".
func Route(r *http.Request) string {
	if route, ok := r.Context().Value(routeKey{}).(*string); ok {
		return *route
	}
	return "unmatched"
}
