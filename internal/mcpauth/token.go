package mcpauth

import (
	"context"
	"log/slog"
	"mime"
	"net/http"

	"github.com/ory/fosite"
)

const (
	// mediaTypeForm is the only body type the token endpoint accepts (RFC 6749 section 4.1.3).
	mediaTypeForm = "application/x-www-form-urlencoded"
	// maxFormBody bounds a token request; real ones, an 8 KiB assertion
	// included, are under 10 KiB.
	maxFormBody int64 = 64 << 10
	// paramGrantType names the grant in a token request.
	paramGrantType = "grant_type"
	// grantOther is the log label of a grant type this server does not offer,
	// so a caller cannot write arbitrary text into the logs.
	grantOther = "other"
)

// errNotForm refuses a token request body that is not form-encoded.
var errNotForm = fosite.ErrInvalidRequest.WithHint("The request body must be application/x-www-form-urlencoded.")

// serveToken serves POST /oauth/token. Client authentication
// (authenticateClient) runs before any grant check, so a refused client
// never learns whether its code or refresh token is valid.
func (s *Server) serveToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// fosite sets no-store on its own answers; this covers every path.
	w.Header().Set("Cache-Control", cacheControlNoStore)

	fallback := fosite.NewAccessRequest(new(fosite.DefaultSession))
	if !isForm(r) {
		s.provider.WriteAccessError(ctx, w, fallback, errNotForm)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBody)

	ar, err := s.provider.NewAccessRequest(ctx, r, new(fosite.DefaultSession))
	if err != nil {
		s.logTokenError(ctx, r, err)

		var req fosite.AccessRequester = fallback
		if ar != nil {
			req = ar
		}

		s.provider.WriteAccessError(ctx, w, req, err)

		return
	}

	resp, err := s.provider.NewAccessResponse(ctx, ar)
	if err != nil {
		s.logTokenError(ctx, r, err)
		s.provider.WriteAccessError(ctx, w, ar, err)

		return
	}

	s.log.InfoContext(ctx, "mcpauth: token issued",
		slog.String("grant_type", grantLabel(r.PostForm.Get(paramGrantType))),
		slog.String("client_id", ar.GetClient().GetID()))
	s.cfg.Metrics.Grant()

	s.provider.WriteAccessResponse(ctx, w, ar, resp)
}

// logTokenError logs a refused token request by its error class only: the
// body carries codes, verifiers, refresh tokens and assertions, and fosite's
// hints can quote it, so the hint goes to debug.
func (s *Server) logTokenError(ctx context.Context, r *http.Request, err error) {
	rfc := fosite.ErrorToRFC6749Error(err)

	level := slog.LevelInfo
	if rfc.CodeField >= http.StatusInternalServerError {
		level = slog.LevelError
	}

	s.log.Log(ctx, level, "mcpauth: token request refused",
		slog.String("grant_type", grantLabel(r.PostForm.Get(paramGrantType))),
		slog.String("error", rfc.ErrorField))
	s.log.DebugContext(ctx, "mcpauth: token request refused detail", slog.String("hint", rfc.HintField))
}

// grantLabel bounds a grant type for logs to the grants this server offers.
func grantLabel(grant string) string {
	if grant == grantAuthorizationCode || grant == grantRefreshToken {
		return grant
	}

	return grantOther
}

func isForm(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))

	return err == nil && mt == mediaTypeForm
}
