package heimdall

import (
	"cmp"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

func heimdallHTTP3RedirectPolicy(endpoint *url.URL) func(*http.Request, []*http.Request) error {
	host, port := heimdallRedirectHost(endpoint), cmp.Or(endpoint.Port(), "443")
	return func(req *http.Request, via []*http.Request) error {
		// Preserve net/http's redirect limit when overriding its policy.
		if len(via) >= 10 {
			return errors.New("stopped after 10 Heimdall redirects")
		}
		target := req.URL
		if target.Scheme != "https" || heimdallRedirectHost(target) != host || cmp.Or(target.Port(), "443") != port {
			return errors.New("HTTP/3 redirect is outside the configured Heimdall origin")
		}
		return nil
	}
}

func heimdallRedirectHost(endpoint *url.URL) string {
	host := endpoint.Hostname()
	if strings.Contains(host, ":") {
		// An IPv6 zone is an interface name, which can be case-sensitive.
		return host
	}
	// Fold ASCII hostname case without equating distinct Unicode hostnames.
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, host)
}
