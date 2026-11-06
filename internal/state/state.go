// Package state defines how gitloop records its state on GitHub: labels, the
// metadata block in issue bodies, and atomic claims.
package state

import (
	"encoding/json"
	"strings"
)

// Issue type labels.
const (
	LabelDecision = "gitloop:decision"
	LabelTask     = "gitloop:task"
)

// Decision status labels.
const (
	StatusOpen       = "status:open"
	StatusInProgress = "status:in-progress"
	StatusResolved   = "status:resolved"
	StatusDismissed  = "status:dismissed"
)

// Task status labels.
const (
	StatusReady   = "status:ready"
	StatusClaimed = "status:claimed"
	StatusRunning = "status:running"
	StatusTesting = "status:testing"
	StatusBlocked = "status:blocked"
	StatusPROpen  = "status:pr-open"
)

// StatusLabels returns every decision and task status label, in a new slice.
func StatusLabels() []string {
	return []string{
		StatusOpen, StatusInProgress, StatusResolved, StatusDismissed,
		StatusReady, StatusClaimed, StatusRunning, StatusTesting, StatusBlocked, StatusPROpen,
	}
}

// DomainLabel returns the label for domain d.
func DomainLabel(d string) string { return "domain:" + d }

// Meta is the machine-readable part of an issue body.
type Meta struct {
	Kind      string   `json:"kind,omitempty"`
	Parent    int      `json:"parent,omitempty"`
	Decision  int      `json:"decision,omitempty"`
	Key       string   `json:"key,omitempty"`
	DependsOn []string `json:"depends_on,omitempty"`
	ParentKey string   `json:"parent_key,omitempty"`
}

const (
	metaOpen  = "<!-- gitloop:"
	metaClose = "-->"
)

// RenderBody appends m to human as an HTML comment, leaving human unchanged.
func RenderBody(human string, m Meta) string {
	// Marshal can't fail on Meta. Its HTML escaping turns ">" into >, so no
	// value can end the comment early.
	data, _ := json.Marshal(m)
	return human + "\n\n" + metaOpen + " " + string(data) + " " + metaClose + "\n"
}

// ParseMeta reads the last metadata block in body, since text above it could
// quote another. It returns false if that block is missing or invalid.
func ParseMeta(body string) (Meta, bool) {
	start := strings.LastIndex(body, metaOpen)
	if start < 0 {
		return Meta{}, false
	}
	payload, _, ok := strings.Cut(body[start+len(metaOpen):], metaClose)
	if !ok {
		return Meta{}, false
	}
	payload = strings.TrimSpace(payload)
	if !strings.HasPrefix(payload, "{") {
		return Meta{}, false
	}
	var m Meta
	if err := json.Unmarshal([]byte(payload), &m); err != nil {
		return Meta{}, false
	}
	return m, true
}
