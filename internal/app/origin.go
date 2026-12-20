package app

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

func sameOriginMutationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requiresTrustedRequestSource(r) && !hasTrustedRequestSource(r) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			if err := json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "trusted same-origin request required"}); err != nil {
				return
			}
			return
		}

		next.ServeHTTP(w, r)
	})
}

func requiresTrustedRequestSource(r *http.Request) bool {
	if r.Method == http.MethodPost {
		return true
	}
	if r.Method != http.MethodGet {
		return false
	}
	if !strings.HasPrefix(r.URL.Path, "/api/challenges/") {
		return false
	}
	return strings.Contains(r.URL.Path, "/hints/") || strings.HasSuffix(r.URL.Path, "/solution")
}

func hasTrustedRequestSource(r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		return requestSourceMatchesHost(r, origin)
	}
	if referer := r.Header.Get("Referer"); referer != "" {
		return requestSourceMatchesHost(r, referer)
	}
	return false
}

func requestSourceMatchesHost(r *http.Request, rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return false
	}
	if !strings.EqualFold(parsed.Scheme, requestScheme(r)) {
		return false
	}

	sourceHost := strings.ToLower(parsed.Hostname())
	sourcePort := normalizePort(parsed.Port(), parsed.Scheme)

	requestHost, requestPort := splitHostPortWithDefault(r.Host, requestScheme(r))
	return isLoopbackHost(sourceHost) && isLoopbackHost(requestHost) && sourcePort == requestPort
}
