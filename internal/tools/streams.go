package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
)

const (
	// methodSubscriptionsListen opens a stream that stays open until the
	// client leaves (SEP-2575).
	methodSubscriptionsListen = "subscriptions/listen"
	// maxListenPeek bounds the body read to recognize a listen request. A
	// listen request is a few hundred bytes, so a larger body is never one.
	maxListenPeek = 64 << 10
)

// endStreamsWhenStopping ends subscriptions/listen streams once stopping is
// closed. Such a stream stays open until the client leaves, so it would hold
// the shutdown drain until its deadline; every other request is passed on
// untouched and finishes. The stateless handler answers GET with 405, so a
// listen request is the only long-lived stream it serves.
func endStreamsWhenStopping(next http.Handler, stopping <-chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listen, err := isListenRequest(r)
		if err != nil {
			http.Error(w, "failed to read body", http.StatusBadRequest)
			return
		}

		if !listen {
			next.ServeHTTP(w, r)
			return
		}

		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		go func() {
			select {
			case <-stopping:
				cancel()
			case <-ctx.Done():
			}
		}()

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// isListenRequest reports whether r is a POST whose JSON-RPC body is a
// subscriptions/listen request. It reads at most maxListenPeek+1 bytes and
// puts them back in front of the rest of the body for the next handler.
func isListenRequest(r *http.Request) (bool, error) {
	if r.Method != http.MethodPost || r.Body == nil {
		return false, nil
	}

	peek, err := io.ReadAll(io.LimitReader(r.Body, maxListenPeek+1))
	r.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(peek), r.Body), Closer: r.Body}

	if err != nil {
		return false, err
	}

	if len(peek) > maxListenPeek {
		return false, nil
	}

	var msg struct {
		Method string `json:"method"`
	}

	// A body that is not one JSON-RPC object (a batch, or invalid JSON) is no
	// listen request; the next handler answers it.
	return json.Unmarshal(peek, &msg) == nil && msg.Method == methodSubscriptionsListen, nil
}

// readCloser reads from a replayed body and closes the original one.
type readCloser struct {
	io.Reader
	io.Closer
}
