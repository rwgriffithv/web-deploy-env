// Package settings owns the speech service's live policy stored in SQLite.
// Environment values seed the first boot only; afterwards the database is
// authoritative.
package settings

import (
	"encoding/json"
)

// Kind is the value type of a setting. The management API exposes it in the
// definition list.
type Kind string

const (
	KindInt   Kind = "int"
	KindFloat Kind = "float"
)

// Definition describes one setting: its type, range, and default. Default, Min,
// and Max are unexported from JSON so MarshalJSON can emit integers for int
// settings and numbers for float settings.
type Definition struct {
	Key     string
	Label   string
	Type    Kind
	Default float64
	Min     float64
	Max     float64
	Unit    string
}

// MarshalJSON emits the wire shape documented by the management API:
// {"key":...,"label":...,"type":"int|float","default":...,"min":...,"max":...}.
func (d Definition) MarshalJSON() ([]byte, error) {
	type wire struct {
		Key     string `json:"key"`
		Label   string `json:"label"`
		Type    Kind   `json:"type"`
		Default any    `json:"default"`
		Min     any    `json:"min"`
		Max     any    `json:"max"`
		Unit    string `json:"unit,omitempty"`
	}
	out := wire{Key: d.Key, Label: d.Label, Type: d.Type, Unit: d.Unit}
	if d.Type == KindInt {
		out.Default = int64(d.Default)
		out.Min = int64(d.Min)
		out.Max = int64(d.Max)
	} else {
		out.Default = d.Default
		out.Min = d.Min
		out.Max = d.Max
	}
	return json.Marshal(out)
}

// Definitions returns the code-defined setting table. Adding a key here is the
// only way to make it storable; unknown keys are rejected.
func Definitions() []Definition {
	out := make([]Definition, len(definitions))
	copy(out, definitions)
	return out
}

var definitions = []Definition{
	{Key: "kws_score", Label: "KWS boosting score", Type: KindFloat, Default: 3.0, Min: 0, Max: 10},
	{Key: "kws_threshold", Label: "KWS detection threshold", Type: KindFloat, Default: 0.1, Min: 0, Max: 1},
	{Key: "kws_confirm_timeout_ms", Label: "ASR confirmation timeout", Type: KindInt, Default: 500, Min: 50, Max: 5000, Unit: "ms"},
	{Key: "kws_confirm_window_ms", Label: "Post-hit confirmation window", Type: KindInt, Default: 800, Min: 100, Max: 5000, Unit: "ms"},
	{Key: "kws_confirm_silence_ms", Label: "Silence that ends the confirmation window", Type: KindInt, Default: 300, Min: 50, Max: 5000, Unit: "ms"},
	{Key: "kws_confirm_budget_per_10s", Label: "Confirmation decodes per session per 10s", Type: KindInt, Default: 3, Min: 1, Max: 60},
	{Key: "kws_ring_buffer_ms", Label: "KWS pre-hit ring buffer", Type: KindInt, Default: 2000, Min: 500, Max: 10000, Unit: "ms"},
	{Key: "asr_partial_interval_ms", Label: "Minimum partial interval", Type: KindInt, Default: 500, Min: 100, Max: 5000, Unit: "ms"},
	{Key: "max_sessions", Label: "Maximum recognition sessions", Type: KindInt, Default: 4, Min: 1, Max: 64},
	{Key: "max_sessions_per_subject", Label: "Maximum recognition sessions per subject", Type: KindInt, Default: 2, Min: 1, Max: 32},
	{Key: "max_session_seconds", Label: "Maximum recognition session duration", Type: KindInt, Default: 3600, Min: 60, Max: 86400, Unit: "seconds"},
	{Key: "max_frame_bytes", Label: "Maximum audio frame size", Type: KindInt, Default: 8192, Min: 1024, Max: 1048576, Unit: "bytes"},
	{Key: "max_queued_audio_ms", Label: "Maximum queued audio", Type: KindInt, Default: 2000, Min: 100, Max: 60000, Unit: "ms"},
	{Key: "idle_timeout_seconds", Label: "Session idle timeout", Type: KindInt, Default: 120, Min: 30, Max: 3600, Unit: "seconds"},
	{Key: "mode_switches_per_minute", Label: "Mode switches per session per minute", Type: KindInt, Default: 30, Min: 1, Max: 600},
	{Key: "tts_speed", Label: "TTS speaking speed", Type: KindFloat, Default: 1.0, Min: 0.5, Max: 2.0},
	{Key: "tts_max_chars", Label: "Maximum TTS characters per request", Type: KindInt, Default: 1000, Min: 1, Max: 4000},
	{Key: "tts_requests_per_minute", Label: "TTS requests per JTI per minute", Type: KindInt, Default: 30, Min: 1, Max: 600},
}
