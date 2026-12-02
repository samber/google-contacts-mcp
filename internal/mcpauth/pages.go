package mcpauth

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	// Template names under templates/.
	tmplConsent = "consent.html"
	tmplError   = "error.html"

	// Security headers of every page. The pages carry no script and must
	// never be framed: the consent page is a clickjacking target. No
	// form-action: browsers that apply it to the redirect after a form would
	// block the consent form's redirect to the upstream and to the client.
	headerCSP       = "default-src 'none'; base-uri 'none'; frame-ancestors 'none'"
	headerNoReferer = "no-referrer"
	mediaTypeHTML   = "text/html; charset=utf-8"

	// restartMCP and restartOther end the error pages: where the user starts
	// again, from the assistant for an MCP sign-in, else where they began.
	restartMCP   = "Start again from your assistant."
	restartOther = "Start the sign-in again."
)

//go:embed templates/*.html
var templatesFS embed.FS

func parseTemplates() (*template.Template, error) {
	t, err := template.ParseFS(templatesFS, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("mcpauth: parse templates: %w", err)
	}

	return t, nil
}

// pageView is what every template receives: the product name for the
// shared parts, and the page's own data.
type pageView struct {
	Product string
	Data    any
}

// consentView is the data of the consent page.
type consentView struct {
	ClientName    string
	ScopeSentence string
	// RedirectTo names where the browser goes back to: the host of an http(s)
	// redirect, scheme://host for a private-use one.
	RedirectTo string
	// Action, Pending and CSRF make up the form.
	Action, Pending, CSRF string
}

// errorPage is an error shown in the user's browser instead of a redirect
// to the client.
type errorPage struct {
	status  int
	Title   string
	Message string
	// retryAfter, when set, is sent as Retry-After.
	retryAfter time.Duration
}

var (
	pageExpired = &errorPage{
		status: http.StatusBadRequest, Title: "Sign-in expired",
		Message: "This sign-in request expired or was already used. " + restartMCP,
	}
	pageBadSession = &errorPage{
		status: http.StatusBadRequest, Title: "Sign-in not verified",
		Message: "This sign-in was not started in this browser, or its session cookie is missing. " + restartMCP,
	}
	pageInternal = &errorPage{
		status: http.StatusInternalServerError, Title: "Something went wrong",
		Message: "The server could not complete the sign-in. Try again in a moment.",
	}
	pageUpstreamFailed = &errorPage{
		status: http.StatusBadGateway, Title: "Sign-in failed",
		Message: "The sign-in could not be completed. " + restartMCP,
	}
	pageStepFailed = &errorPage{
		status: http.StatusBadRequest, Title: "Sign-in not completed",
		Message: "The sign-in could not be completed. " + restartMCP,
	}
	pageDeclined = &errorPage{
		status: http.StatusForbidden, Title: "Access declined",
		Message: "You declined access, so nothing was connected. " + restartMCP,
	}
	pageUnknownClient = &errorPage{
		status: http.StatusBadRequest, Title: "Unknown application",
		Message: "This application is not registered with this server, or its metadata could not be fetched.",
	}
	pageInvalidRedirect = &errorPage{
		status: http.StatusBadRequest, Title: "Invalid redirect",
		Message: "The application asked to return to an address it did not register, or one that is not allowed.",
	}
	pageMalformed = &errorPage{
		status: http.StatusBadRequest, Title: "Invalid request",
		Message: "The authorization request is malformed: a parameter is repeated or too long.",
	}
	pageResponseMode = &errorPage{
		status: http.StatusBadRequest, Title: "Unsupported request",
		Message: "This server only returns authorization responses in the query string.",
	}
	pageBadForm = &errorPage{
		status: http.StatusBadRequest, Title: "Bad request",
		Message: "The form could not be read.",
	}
)

// busyPage is shown when the global sign-in budget is spent.
func busyPage(retry time.Duration) *errorPage {
	return &errorPage{
		status: http.StatusTooManyRequests, Title: "Too many sign-ins",
		Message:    "The server is receiving too many sign-in requests. Wait a moment, then start again from your assistant.",
		retryAfter: retry,
	}
}

// forKind words pg for a sign-in of kind: one of the app's own kinds is not
// restarted from an assistant.
func (pg *errorPage) forKind(kind string) *errorPage {
	if kind == KindMCP {
		return pg
	}

	c := *pg
	c.Message = strings.ReplaceAll(c.Message, restartMCP, restartOther)

	return &c
}

// RenderPage renders the page template name with data, in the shared layout
// and with the pages' security headers. The page is rendered in full before
// anything is sent, so a template error never sends half a page.
func (s *Server) RenderPage(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	var buf bytes.Buffer
	if err := s.pages.ExecuteTemplate(&buf, name, pageView{Product: s.cfg.Branding.ProductName, Data: data}); err != nil {
		s.log.ErrorContext(r.Context(), "mcpauth: render page", slog.String("template", name), slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	setPageHeaders(w.Header())
	w.WriteHeader(status)

	if _, err := buf.WriteTo(w); err != nil {
		s.log.DebugContext(r.Context(), "mcpauth: write page", slog.Any("error", err))
	}
}

// renderError shows pg.
func (s *Server) renderError(w http.ResponseWriter, r *http.Request, pg *errorPage) {
	if pg.retryAfter > 0 {
		w.Header().Set(headerRetryAfter, retryAfterValue(pg.retryAfter))
	}

	s.RenderPage(w, r, pg.status, tmplError, pg)
}

// setPageHeaders sets the content type and the security headers of a page:
// no script, no framing, no caching, no Referer.
func setPageHeaders(h http.Header) {
	h.Set("Content-Type", mediaTypeHTML)
	h.Set("Cache-Control", cacheControlNoStore)
	h.Set("Content-Security-Policy", headerCSP)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", headerNoReferer)
}
