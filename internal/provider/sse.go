package provider

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
)

// SSEEvent is one parsed Server-Sent Events frame.
type SSEEvent struct {
	Event string
	Data  string
}

// ParseSSE reads SSE frames from r, invoking fn until EOF or fn error.
func ParseSSE(r io.Reader, fn func(ev SSEEvent) error) error {
	br := bufio.NewScanner(r)
	br.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	var (
		event string
		data  strings.Builder
	)
	flush := func() error {
		if data.Len() == 0 && event == "" {
			return nil
		}
		out := fn(SSEEvent{Event: event, Data: data.String()})
		event = ""
		data.Reset()
		return out
	}
	for br.Scan() {
		line := br.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				return err
			}
		case strings.HasPrefix(line, ":"):
			// comment / keep-alive
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := br.Err(); err != nil {
		return err
	}
	return flush()
}

// RewriteSSEModel replaces the "model" field inside an SSE JSON payload.
func RewriteSSEModel(payload []byte, model string) []byte {
	var v map[string]any
	if err := json.Unmarshal(payload, &v); err != nil {
		return payload
	}
	v["model"] = model
	out, err := json.Marshal(v)
	if err != nil {
		return payload
	}
	return out
}
