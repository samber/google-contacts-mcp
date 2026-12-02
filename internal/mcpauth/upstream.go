package mcpauth

import "net/http"

// Pending is a sign-in held open between the authorization request and the code.
// Later tasks add its stored fields; apps use it through the methods below.
type Pending struct {
	appData []byte
}

// SetAppData stores the app's own data in the pending sign-in, for an app step.
func (p *Pending) SetAppData(b []byte) { p.appData = b }

// AppData returns what SetAppData stored.
func (p *Pending) AppData() []byte { return p.appData }

// FinishResult is what an upstream callback returns.
type FinishResult struct {
	// UserID is the app's user id once sign-in is complete.
	UserID string
	// AppStep is true when the app wrote the response itself and will call
	// Server.Resume with the user id once its step is done.
	AppStep bool
}

// Upstream is the app's sign-in with Google, Trakt, Tesla...
type Upstream interface {
	// Start redirects the browser to the upstream provider.
	Start(w http.ResponseWriter, r *http.Request, p *Pending) error
	// Finish handles the upstream callback.
	Finish(w http.ResponseWriter, r *http.Request, p *Pending) (FinishResult, error)
}
