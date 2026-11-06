package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseRepo_TeamOrUsers(t *testing.T) {
	r, err := ParseRepo([]byte(`
version: "1.0"
domains:
  backend:
    team: acme/backend-leads
  docs:
    users: [alice, bob]
`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Version != "1.0" || r.BaseBranch != "main" {
		t.Errorf("repo = %+v", r)
	}
	if r.Domains["backend"].Team != "acme/backend-leads" {
		t.Errorf("backend = %+v", r.Domains["backend"])
	}
	if !reflect.DeepEqual(r.Domains["docs"].Users, []string{"alice", "bob"}) {
		t.Errorf("docs = %+v", r.Domains["docs"])
	}
	if got := r.DomainNames(); !reflect.DeepEqual(got, []string{"backend", "docs"}) {
		t.Errorf("names = %v", got)
	}
}

func TestParseRepo_BaseBranchOverride(t *testing.T) {
	r, err := ParseRepo([]byte("version: \"1.0\"\nbase_branch: trunk\n"))
	if err != nil || r.BaseBranch != "trunk" {
		t.Errorf("r=%+v err=%v", r, err)
	}
}

func TestParseRepo_RejectsBothOrNeither(t *testing.T) {
	for name, y := range map[string]string{
		"both":    "domains:\n  a:\n    team: o/s\n    users: [x]\n",
		"neither": "domains:\n  a: {}\n",
	} {
		_, err := ParseRepo([]byte(y))
		if err == nil || !strings.Contains(err.Error(), `"a"`) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestParseRepo_TeamMustBeOrgSlash(t *testing.T) {
	for _, team := range []string{"backend-leads", "/x", "o/", "a/b/c"} {
		_, err := ParseRepo([]byte("domains:\n  a:\n    team: " + team + "\n"))
		if err == nil || !strings.Contains(err.Error(), "org/slug") {
			t.Errorf("team %q: err = %v", team, err)
		}
	}
}

func TestParseRepo_RejectsUnknownField(t *testing.T) {
	if _, err := ParseRepo([]byte("bogus: 1\n")); err == nil {
		t.Error("expected error")
	}
}
