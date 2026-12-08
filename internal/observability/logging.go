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

type (
	EventType string
	Logger    struct {
		traceID string
		enc     *json.Encoder
	}
)

const (
	EventFunctionStart EventType = "Function_Start"
	EventFunctionEnd   EventType = "Function_End"
	EventBranch        EventType = "Branch"
	EventError         EventType = "Error"
	EventPoint         EventType = "Point"
)

func NewLogger(traceID string) *Logger { return NewLoggerWithWriter(traceID, os.Stderr) }
func NewLoggerWithWriter(traceID string, w io.Writer) *Logger {
	if traceID == "" {
		traceID = NewTraceID()
	}
	return &Logger{traceID, json.NewEncoder(w)}
}
func NewTraceID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
func (l *Logger) TraceID() string { return l.traceID }
func (l *Logger) Log(spanID string, event EventType, payload map[string]any) {
	_ = l.enc.Encode(struct {
		Timestamp string         `json:"timestamp"`
		TraceID   string         `json:"trace_id"`
		SpanID    string         `json:"span_id"`
		EventType EventType      `json:"event_type"`
		Payload   map[string]any `json:"payload,omitempty"`
	}{time.Now().UTC().Format(time.RFC3339Nano), l.traceID, spanID, event, payload})
}
func (l *Logger) logWith(spanID string, event EventType, k string, v any, payload map[string]any) {
	if payload == nil {
		payload = map[string]any{}
	}
	payload[k] = v
	l.Log(spanID, event, payload)
}
func (l *Logger) LogError(spanID string, err error, payload map[string]any) {
	l.logWith(spanID, EventError, "error", err.Error(), payload)
}
func (l *Logger) LogFunctionStart(spanID string, payload map[string]any) string {
	l.Log(spanID, EventFunctionStart, payload)
	return spanID
}
func (l *Logger) LogFunctionEnd(spanID string, duration time.Duration, payload map[string]any) {
	l.logWith(spanID, EventFunctionEnd, "duration_ms", duration.Milliseconds(), payload)
}
