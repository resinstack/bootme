// Command bootme-plugin-example is a minimal bootme exec plugin. It boots every
// host whose MAC starts with a configured prefix.
//
//	backends:
//	  - type: exec
//	    command: bootme-plugin-example
//	    config: { prefix: "52:54:00" }
package main

import (
	"context"
	"encoding/json"
	"log"
	"strings"

	"github.com/the-maldridge/bootme/plugin"
)

type example struct {
	Prefix string `json:"prefix"`
}

// Init is optional; implement it to receive configuration.
func (e *example) Init(_ context.Context, config json.RawMessage, _ string) error {
	if config == nil {
		return nil
	}
	return json.Unmarshal(config, e)
}

func (e *example) Lookup(_ context.Context, r *plugin.Request) (plugin.Decision, error) {
	if !strings.HasPrefix(r.MAC, e.Prefix) {
		return plugin.Decision{}, plugin.ErrNoMatch
	}
	return plugin.Decision{Script: "echo Hello {{.MAC}}\nshell\n"}, nil
}

func main() {
	if err := plugin.Serve(&example{}); err != nil {
		log.Fatal(err)
	}
}
