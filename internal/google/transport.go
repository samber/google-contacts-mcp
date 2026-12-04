package google

import "net/http"

// headerUserAgent names the request header that identifies the calling software.
const headerUserAgent = "User-Agent"

// UserAgentTransport returns a transport that sends ua as the User-Agent of
// every request it carries through base (http.DefaultTransport when nil). It
// replaces any User-Agent set before it, such as the People API client
// library's own, so Google sees one name for every call of this server.
func UserAgentTransport(base http.RoundTripper, ua string) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}

	return &userAgentTransport{base: base, ua: ua}
}

type userAgentTransport struct {
	base http.RoundTripper
	ua   string
}

// RoundTrip implements http.RoundTripper. It sends a copy of req: a
// RoundTripper must not change the request it is given.
func (t *userAgentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Header.Set(headerUserAgent, t.ua)

	return t.base.RoundTrip(out)
}

// NoRedirect is an http.Client CheckRedirect that never follows a redirect:
// the client returns the 3xx answer itself, which callers treat as an error.
func NoRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}
