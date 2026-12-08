package plugin

import "encoding/json"

// The exec plugin protocol is newline-delimited JSON: one message per line,
// Messages on the plugin's stdin and Replies on its stdout.

// ProtocolVersion is sent to plugins in the init message.
const ProtocolVersion = 1

// MaxMessageSize is the largest line either side may send.
const MaxMessageSize = 1 << 20

// Message types.
const (
	TypeInit   = "init"
	TypeReady  = "ready"
	TypeLookup = "lookup"
)

// Message is sent from bootme to a plugin.
type Message struct {
	Type string `json:"type"`

	// init
	Version  int             `json:"version,omitempty"`
	Config   json.RawMessage `json:"config,omitempty"`
	HTTPBase string          `json:"http_base,omitempty"`

	// lookup
	ID      uint64   `json:"id,omitempty"`
	Request *Request `json:"request,omitempty"`
}

// Reply is sent from a plugin to bootme. A lookup reply carries the lookup's
// ID and exactly one of Decision, NoMatch and Error. The reply to init has
// Type "ready", or Error if the plugin cannot start.
type Reply struct {
	Type     string    `json:"type,omitempty"`
	ID       uint64    `json:"id,omitempty"`
	Decision *Decision `json:"decision,omitempty"`
	NoMatch  bool      `json:"no_match,omitempty"`
	Error    string    `json:"error,omitempty"`
}
