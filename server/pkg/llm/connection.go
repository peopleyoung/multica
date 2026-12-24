package llm

// ConnectionTest describes only protocol health, never upstream content or credentials.
// Checks and RuntimeVersion are additive for older desktop clients.
type ConnectionTest struct {
	OK             bool              `json:"ok"`
	Stage          string            `json:"stage"`
	Code           string            `json:"code"`
	DurationMs     int64             `json:"duration_ms"`
	Checks         []ConnectionCheck `json:"checks,omitempty"`
	RuntimeVersion string            `json:"runtime_version,omitempty"`
}

type ConnectionCheck struct {
	OK         bool   `json:"ok"`
	Stage      string `json:"stage"`
	Code       string `json:"code"`
	DurationMs int64  `json:"duration_ms"`
}
