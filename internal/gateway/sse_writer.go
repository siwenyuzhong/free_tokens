package gateway

import (
	"encoding/json"
	"net/http"
)

// sseFlusher writes OpenAI-style SSE frames and knows whether any byte
// escaped to the client (which decides if failover is still possible).
type sseFlusher struct {
	w       http.ResponseWriter
	hdrSent bool
	anySent bool
}

func (f *sseFlusher) started() bool { return f.anySent }

func (f *sseFlusher) ensureHeader() {
	if f.hdrSent {
		return
	}
	f.w.Header().Set("Content-Type", "text/event-stream")
	f.w.Header().Set("Cache-Control", "no-cache")
	f.w.Header().Set("Connection", "keep-alive")
	f.w.WriteHeader(http.StatusOK)
	f.hdrSent = true
}

func (f *sseFlusher) send(data []byte) error {
	f.ensureHeader()
	if _, err := f.w.Write([]byte("data: ")); err != nil {
		return err
	}
	if _, err := f.w.Write(data); err != nil {
		return err
	}
	if _, err := f.w.Write([]byte("\n\n")); err != nil {
		return err
	}
	f.anySent = true
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return nil
}

// sendEvent writes a named SSE frame (Anthropic's protocol uses event: lines).
func (f *sseFlusher) sendEvent(event string, data []byte) error {
	f.ensureHeader()
	if _, err := f.w.Write([]byte("event: " + event + "\ndata: ")); err != nil {
		return err
	}
	if _, err := f.w.Write(data); err != nil {
		return err
	}
	if _, err := f.w.Write([]byte("\n\n")); err != nil {
		return err
	}
	f.anySent = true
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return nil
}

func (f *sseFlusher) sendError(err error) error {
	payload, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": err.Error(), "type": "upstream_error"},
	})
	if writeErr := f.send(payload); writeErr != nil {
		return writeErr
	}
	_, wErr := f.w.Write([]byte("data: [DONE]\n\n"))
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return wErr
}
