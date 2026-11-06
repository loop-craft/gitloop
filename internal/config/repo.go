package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Repo is the contents of .gitloop/config.yml.
type Repo struct {
	Version    string                     `yaml:"version"`
	BaseBranch string                     `yaml:"base_branch"`
	Domains    map[string]DomainAuthority `yaml:"domains"`
}

// DomainAuthority names who may approve work in a domain: exactly one of a
// GitHub team ("org/slug") or an explicit list of users.
type DomainAuthority struct {
	Team  string   `yaml:"team"`
	Users []string `yaml:"users"`
}

// ParseRepo decodes and validates repo config, applying defaults.
func ParseRepo(data []byte) (*Repo, error) {
	var r Repo
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse repo config: %w", err)
	}
	if r.BaseBranch == "" {
		r.BaseBranch = "main"
	}
	for _, name := range r.DomainNames() {
		d := r.Domains[name]
		hasTeam, hasUsers := d.Team != "", len(d.Users) > 0
		if hasTeam == hasUsers {
			return nil, fmt.Errorf("repo config: domain %q must set exactly one of team or users", name)
		}
		if hasTeam {
			org, slug, ok := strings.Cut(d.Team, "/")
			if !ok || org == "" || slug == "" || strings.Contains(slug, "/") {
				return nil, fmt.Errorf("repo config: domain %q team %q must be of the form org/slug", name, d.Team)
			}
		}
	}
	return &r, nil
}

// DomainNames returns the configured domain names in sorted order.
func (r *Repo) DomainNames() []string {
	names := make([]string, 0, len(r.Domains))
	for n := range r.Domains {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
