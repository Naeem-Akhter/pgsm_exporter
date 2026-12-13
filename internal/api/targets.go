package api

import (
	"net/http"
	"slices"
	"strings"
)

// Targets serves the API of several monitored servers (--config.targets).
// Every request names one with ?target=<name>; the handler for that
// target answers it as if it were the only one.
func Targets(handlers map[string]http.Handler) http.Handler {
	names := make([]string, 0, len(handlers))
	for n := range handlers {
		names = append(names, n)
	}
	slices.Sort(names)
	list := strings.Join(names, ", ")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("target")
		if name == "" {
			writeError(w, http.StatusBadRequest, "target is required: one of "+list)
			return
		}
		h, ok := handlers[name]
		if !ok {
			writeError(w, http.StatusNotFound, "unknown target "+name+": one of "+list)
			return
		}
		h.ServeHTTP(w, r)
	})
}
