// Package observability provides structured JSON-lines logging for pipelines.
package observability

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

// EventType enumerates structured log event types.
type EventType string

const (
	EventFunctionStart EventType = "Function_Start"
	EventFunctionEnd   EventType = "Function_End"
	EventBranch        EventType = "Branch"
	EventError         EventType = "Error"
	EventPoint         EventType = "Point"
)

// Logger emits JSON-structured log lines with trace and span correlation.
type Logger struct {
	traceID string
	out     io.Writer
	enc     *json.Encoder
}

// NewLogger returns a Logger writing to stderr.
func NewLogger(traceID string) *Logger { return NewLoggerWithWriter(traceID, os.Stderr) }

// NewLoggerWithWriter returns a Logger writing to w, generating a traceID when empty.
func NewLoggerWithWriter(traceID string, w io.Writer) *Logger {
	if traceID == "" {
		traceID = NewTraceID()
	}
	return &Logger{traceID: traceID, out: w, enc: json.NewEncoder(w)}
}

// NewTraceID generates a random 16-byte hex-encoded trace ID.
func NewTraceID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// TraceID returns the trace ID used by this logger.
func (l *Logger) TraceID() string { return l.traceID }

// Log emits one structured JSON log line.
func (l *Logger) Log(spanID string, event EventType, payload map[string]any) {
	_ = l.enc.Encode(struct {
		Timestamp string         `json:"timestamp"`
		TraceID   string         `json:"trace_id"`
		SpanID    string         `json:"span_id"`
		EventType EventType      `json:"event_type"`
		Payload   map[string]any `json:"payload,omitempty"`
	}{
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		TraceID:   l.traceID,
		SpanID:    spanID,
		EventType: event,
		Payload:   payload,
	})
}

// LogError emits an EventError line with err included in payload.
func (l *Logger) LogError(spanID string, err error, payload map[string]any) {
	if payload == nil {
		payload = map[string]any{}
	}
	payload["error"] = err.Error()
	l.Log(spanID, EventError, payload)
}

// LogFunctionStart emits an EventFunctionStart line and returns spanID.
func (l *Logger) LogFunctionStart(spanID string, payload map[string]any) string {
	l.Log(spanID, EventFunctionStart, payload)
	return spanID
}

// LogFunctionEnd emits an EventFunctionEnd line with duration_ms in payload.
func (l *Logger) LogFunctionEnd(spanID string, duration time.Duration, payload map[string]any) {
	if payload == nil {
		payload = map[string]any{}
	}
	payload["duration_ms"] = duration.Milliseconds()
	l.Log(spanID, EventFunctionEnd, payload)
}
