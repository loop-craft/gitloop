package state

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestDomainLabel(t *testing.T) {
	if got := DomainLabel("backend"); got != "domain:backend" {
		t.Fatalf("got %q", got)
	}
}

func TestMetaRoundTrip(t *testing.T) {
	want := Meta{Kind: "task", Parent: 7, Decision: 42, Key: "user-table", DependsOn: []string{"a", "b"}, ParentKey: "root"}
	got, ok := ParseMeta(RenderBody("Some human text.", want))
	if !ok {
		t.Fatal("ParseMeta returned false")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestMetaRoundTrip_ValueContainingCommentTerminator(t *testing.T) {
	want := Meta{Kind: "task", Key: "a --> <!-- gitloop: {} -->"}
	got, ok := ParseMeta(RenderBody("human", want))
	if !ok || got.Key != want.Key {
		t.Fatalf("got %+v, %v", got, ok)
	}
}

func TestParseMeta_Absent(t *testing.T) {
	for _, body := range []string{"", "just text", "<!-- some other comment -->"} {
		if _, ok := ParseMeta(body); ok {
			t.Errorf("ParseMeta(%q) = true", body)
		}
	}
}

func TestParseMeta_LastBlockWins(t *testing.T) {
	quoted := "Earlier the bot wrote <!-- gitloop: {\"kind\":\"task\",\"key\":\"quoted\"} --> as metadata."
	got, ok := ParseMeta(RenderBody(quoted, Meta{Kind: "decision", Key: "real"}))
	if !ok || got.Key != "real" || got.Kind != "decision" {
		t.Fatalf("got %+v, %v", got, ok)
	}
}

func TestParseMeta_Invalid(t *testing.T) {
	cases := map[string]string{
		"invalid json":              `<!-- gitloop: {nope} -->`,
		"wrong field type":          `<!-- gitloop: {"parent":"seven"} -->`,
		"not an object":             `<!-- gitloop: null -->`,
		"unterminated":              `<!-- gitloop: {"kind":"task"}`,
		"invalid last, valid prior": `<!-- gitloop: {"kind":"task"} --> <!-- gitloop: {bad} -->`,
	}
	for name, body := range cases {
		if m, ok := ParseMeta(body); ok {
			t.Errorf("%s: ParseMeta = %+v, true", name, m)
		}
	}
}

func TestRenderBody_KeepsHumanText(t *testing.T) {
	human := "# Title\n\nDetails with `code` & <b>tags</b>.\n"
	body := RenderBody(human, Meta{Kind: "task"})
	if !strings.HasPrefix(body, human) {
		t.Fatalf("human text not preserved: %q", body)
	}
	if !strings.Contains(body, "<!-- gitloop: {") || !strings.HasSuffix(strings.TrimSpace(body), "-->") {
		t.Fatalf("metadata block missing: %q", body)
	}
}

// TestStatusLabels_CoversEveryStatusConstant reads this package's source, so a
// status added to the constants can't be missed by StatusLabels, and so by init.
func TestStatusLabels_CoversEveryStatusConstant(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "state.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || !strings.HasPrefix(spec.Names[0].Name, "Status") {
			return true
		}
		value, err := strconv.Unquote(spec.Values[0].(*ast.BasicLit).Value)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, value)
		return true
	})
	if len(want) == 0 {
		t.Fatal("found no Status constants")
	}
	got := StatusLabels()
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("StatusLabels() = %v, want %v", got, want)
	}
}

func TestStatusLabels_ReturnsAFreshSlice(t *testing.T) {
	StatusLabels()[0] = "changed"
	if StatusLabels()[0] == "changed" {
		t.Fatal("callers share one slice")
	}
}
