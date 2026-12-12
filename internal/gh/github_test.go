package gh

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// testServer returns a client talking to a ServeMux. Unregistered routes answer
// 404, so a wrong request path shows up as a failed assertion.
func testServer(t *testing.T) (*githubClient, *http.ServeMux) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := newGithubClient(srv.URL+"/", "test-token", "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	return c, mux
}

func reply(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	io.WriteString(w, body)
}

func replyWith(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { reply(w, status, body) }
}

func readBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Errorf("decode request body: %v", err)
	}
	return m
}

func TestGithubClient_New(t *testing.T) {
	t.Run("bad slug", func(t *testing.T) {
		for _, slug := range []string{"", "o", "o/", "/r", "o/r/x"} {
			t.Setenv("GH_TOKEN", "x")
			if _, err := New(ctx, slug); err == nil {
				t.Errorf("slug %q accepted", slug)
			}
		}
	})
	t.Run("uses env token", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "x")
		if c, err := New(ctx, "o/r"); err != nil || c == nil {
			t.Fatalf("New = %v, %v", c, err)
		}
	})
}

func TestResolveToken_Order(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	ghCalls := 0
	ghAuth := func(context.Context) (string, error) { ghCalls++; return "from-gh\n", nil }

	got, err := resolveToken(ctx, env(map[string]string{"GH_TOKEN": "a", "GITHUB_TOKEN": "b"}), ghAuth)
	if err != nil || got != "a" {
		t.Fatalf("GH_TOKEN first: %q, %v", got, err)
	}
	got, err = resolveToken(ctx, env(map[string]string{"GITHUB_TOKEN": "b"}), ghAuth)
	if err != nil || got != "b" {
		t.Fatalf("GITHUB_TOKEN second: %q, %v", got, err)
	}
	if ghCalls != 0 {
		t.Fatalf("gh called %d times despite env token", ghCalls)
	}
	got, err = resolveToken(ctx, env(nil), ghAuth)
	if err != nil || got != "from-gh" {
		t.Fatalf("gh fallback: %q, %v", got, err)
	}
	boom := errors.New("boom")
	if _, err = resolveToken(ctx, env(nil), func(context.Context) (string, error) { return "", boom }); !errors.Is(err, boom) {
		t.Fatalf("gh failure: %v", err)
	}
	if _, err = resolveToken(ctx, env(nil), func(context.Context) (string, error) { return " \n", nil }); err == nil {
		t.Fatal("empty gh output accepted")
	}
}

func TestGithubClient_SendsToken(t *testing.T) {
	c, mux := testServer(t)
	var auth string
	mux.HandleFunc("GET /repos/o/r/issues/1", func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		reply(w, 200, `{"number":1}`)
	})
	if _, err := c.GetIssue(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer test-token" {
		t.Fatalf("Authorization = %q", auth)
	}
}

func TestGithubClient_GetIssueMapsFields(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/issues/5", replyWith(200, `{
		"number":5,"title":"T","body":"B","state":"closed","state_reason":"not_planned",
		"labels":[{"name":"a"},{"name":"b"}],"assignees":[{"login":"alice"}],"user":{"login":"bob"}}`))
	got, err := c.GetIssue(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got.Number != 5 || got.Title != "T" || got.Body != "B" || got.State != "closed" ||
		got.StateReason != "not_planned" || got.Author != "bob" ||
		fmt.Sprint(got.Labels) != "[a b]" || fmt.Sprint(got.Assignees) != "[alice]" {
		t.Fatalf("got %+v", got)
	}
}

func TestGithubClient_404MapsToErrNotFound(t *testing.T) {
	c, _ := testServer(t)
	if _, err := c.GetIssue(ctx, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_ServerErrorIsNotErrNotFound(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/issues/1", replyWith(500, `{"message":"oops"}`))
	if _, err := c.GetIssue(ctx, 1); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_GetIssueOnPullRequestIsNotFound(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/issues/5", replyWith(200, `{"number":5,"pull_request":{"url":"u"}}`))
	if _, err := c.GetIssue(ctx, 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_CreateIssue(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("POST /repos/o/r/issues", func(w http.ResponseWriter, r *http.Request) {
		b := readBody(t, r)
		if b["title"] != "T" || b["body"] != "B" || fmt.Sprint(b["labels"]) != "[x]" || fmt.Sprint(b["assignees"]) != "[alice]" {
			t.Errorf("body = %v", b)
		}
		reply(w, 201, `{"number":9,"title":"T","state":"open","user":{"login":"bot"}}`)
	})
	got, err := c.CreateIssue(ctx, NewIssue{Title: "T", Body: "B", Labels: []string{"x"}, Assignees: []string{"alice"}})
	if err != nil || got.Number != 9 || got.Author != "bot" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestGithubClient_ListIssuesPaginatesAndDropsPRs(t *testing.T) {
	c, mux := testServer(t)
	var srvURL string
	var queries []string
	mux.HandleFunc("GET /repos/o/r/issues", func(w http.ResponseWriter, r *http.Request) {
		srvURL = "http://" + r.Host
		q := r.URL.Query()
		queries = append(queries, q.Get("page"))
		if q.Get("labels") != "a,b" || q.Get("state") != "all" || q.Get("per_page") != "100" {
			t.Errorf("query = %v", q)
		}
		if q.Get("page") == "2" {
			reply(w, 200, `[{"number":3}]`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/issues?page=2>; rel="next"`, srvURL))
		reply(w, 200, `[{"number":1},{"number":2,"pull_request":{"url":"u"}}]`)
	})
	got, err := c.ListIssues(ctx, []string{"a", "b"}, "all")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Number != 1 || got[1].Number != 3 {
		t.Fatalf("got %+v", got)
	}
	if len(queries) != 2 {
		t.Fatalf("pages fetched: %v", queries)
	}
}

func TestGithubClient_ListIssuesPropagatesLaterPageError(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/issues", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			reply(w, 500, `{"message":"oops"}`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/o/r/issues?page=2>; rel="next"`, r.Host))
		reply(w, 200, `[{"number":1}]`)
	})
	if got, err := c.ListIssues(ctx, nil, "open"); err == nil {
		t.Fatalf("partial list returned without error: %+v", got)
	}
}

func TestGithubClient_EditLabels(t *testing.T) {
	c, mux := testServer(t)
	var calls []string
	mux.HandleFunc("POST /repos/o/r/issues/1/labels", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "add")
		reply(w, 200, `[]`)
	})
	mux.HandleFunc("DELETE /repos/o/r/issues/1/labels/status:ready", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "remove")
		reply(w, 200, `[]`)
	})
	if err := c.EditLabels(ctx, 1, []string{"status:claimed"}, []string{"status:ready"}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(calls) != "[add remove]" {
		t.Fatalf("calls = %v", calls)
	}
}

func TestGithubClient_EditLabelsRemovingAbsentLabelIsFine(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("DELETE /repos/o/r/issues/1/labels/x", replyWith(404, `{"message":"Label does not exist"}`))
	if err := c.EditLabels(ctx, 1, nil, []string{"x"}); err != nil {
		t.Fatal(err)
	}
}

func TestGithubClient_EditLabelsMissingIssueIsNotFound(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("DELETE /repos/o/r/issues/1/labels/x", replyWith(404, `{"message":"Not Found"}`))
	if err := c.EditLabels(ctx, 1, nil, []string{"x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_SetAssignees(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("PATCH /repos/o/r/issues/1", func(w http.ResponseWriter, r *http.Request) {
		if fmt.Sprint(readBody(t, r)["assignees"]) != "[Alice]" {
			t.Errorf("wrong assignees sent")
		}
		reply(w, 200, `{"number":1,"assignees":[{"login":"alice"}]}`)
	})
	if err := c.SetAssignees(ctx, 1, []string{"Alice"}); err != nil {
		t.Fatal(err)
	}
}

func TestGithubClient_SetAssigneesNilClearsWithEmptyArray(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("PATCH /repos/o/r/issues/1", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"assignees":[]`) {
			t.Errorf("body = %s", raw)
		}
		reply(w, 200, `{"number":1}`)
	})
	if err := c.SetAssignees(ctx, 1, nil); err != nil {
		t.Fatal(err)
	}
}

// GitHub answers 200 and drops assignees who lack repo access, which would
// otherwise look like a successful claim.
func TestGithubClient_SetAssigneesDetectsSilentDrop(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("PATCH /repos/o/r/issues/1", replyWith(200, `{"number":1,"assignees":[]}`))
	if err := c.SetAssignees(ctx, 1, []string{"alice"}); err == nil {
		t.Fatal("dropped assignee not reported")
	}
}

func TestGithubClient_CloseIssueSendsReason(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("PATCH /repos/o/r/issues/1", func(w http.ResponseWriter, r *http.Request) {
		b := readBody(t, r)
		if b["state"] != "closed" || b["state_reason"] != "not_planned" {
			t.Errorf("body = %v", b)
		}
		reply(w, 200, `{"number":1}`)
	})
	if err := c.CloseIssue(ctx, 1, "not_planned"); err != nil {
		t.Fatal(err)
	}
}

func TestGithubClient_Comment(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("POST /repos/o/r/issues/1/comments", func(w http.ResponseWriter, r *http.Request) {
		if b := readBody(t, r); b["body"] != "hi" {
			t.Errorf("body = %v", b)
		}
		reply(w, 201, `{}`)
	})
	if err := c.Comment(ctx, 1, "hi"); err != nil {
		t.Fatal(err)
	}
}

func TestGithubClient_ListCommentsPaginates(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			reply(w, 200, `[{"body":"c"}]`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/o/r/issues/7/comments?page=2>; rel="next"`, r.Host))
		reply(w, 200, `[{"body":"a"},{"body":"b"}]`)
	})
	got, err := c.ListComments(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("got %q", got)
	}
}

func TestGithubClient_ListCommentsPropagatesLaterPageError(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			reply(w, 500, `{"message":"oops"}`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/o/r/issues/7/comments?page=2>; rel="next"`, r.Host))
		reply(w, 200, `[{"body":"a"}]`)
	})
	if got, err := c.ListComments(ctx, 7); err == nil {
		t.Fatalf("partial list returned without error: %q", got)
	}
}

func TestGithubClient_EnsureLabels(t *testing.T) {
	c, mux := testServer(t)
	var names []string
	mux.HandleFunc("POST /repos/o/r/labels", func(w http.ResponseWriter, r *http.Request) {
		name := readBody(t, r)["name"].(string)
		names = append(names, name)
		if name == "exists" {
			reply(w, 422, `{"message":"Validation Failed","errors":[{"resource":"Label","code":"already_exists","field":"name"}]}`)
			return
		}
		reply(w, 201, `{}`)
	})
	if err := c.EnsureLabels(ctx, []string{"exists", "new"}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(names) != "[exists new]" {
		t.Fatalf("names = %v", names)
	}
}

func TestGithubClient_EnsureLabelsOtherValidationFails(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("POST /repos/o/r/labels", replyWith(422,
		`{"message":"Validation Failed","errors":[{"resource":"Label","code":"invalid","field":"name"}]}`))
	if err := c.EnsureLabels(ctx, []string{"bad"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestGithubClient_BranchSHA(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/git/ref/heads/feat/x", replyWith(200, `{"ref":"refs/heads/feat/x","object":{"sha":"abc"}}`))
	sha, err := c.BranchSHA(ctx, "feat/x")
	if err != nil || sha != "abc" {
		t.Fatalf("got %q, %v", sha, err)
	}
	if _, err := c.BranchSHA(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_CreateRefSendsFullName(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("POST /repos/o/r/git/refs", func(w http.ResponseWriter, r *http.Request) {
		b := readBody(t, r)
		if b["ref"] != "refs/gitloop/claims/task-1" || b["sha"] != "abc" {
			t.Errorf("body = %v", b)
		}
		reply(w, 201, `{}`)
	})
	if err := c.CreateRef(ctx, "refs/gitloop/claims/task-1", "abc"); err != nil {
		t.Fatal(err)
	}
}

func TestGithubClient_CreateRefRejectsShortName(t *testing.T) {
	c, _ := testServer(t)
	if err := c.CreateRef(ctx, "gitloop/claims/task-1", "abc"); err == nil || errors.Is(err, ErrRefExists) {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_CreateRefExistsMapsToErrRefExists(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("POST /repos/o/r/git/refs", replyWith(422, `{"message":"Reference already exists"}`))
	if err := c.CreateRef(ctx, "refs/gitloop/claims/task-1", "abc"); !errors.Is(err, ErrRefExists) {
		t.Fatalf("err = %v", err)
	}
}

// A rejected namespace must not read as a lost claim race, or Claim would
// report "someone else holds it" forever.
func TestGithubClient_CreateRefOther422IsNotErrRefExists(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("POST /repos/o/r/git/refs", replyWith(422, `{"message":"Reference name is invalid"}`))
	err := c.CreateRef(ctx, "refs/gitloop/claims/task-1", "abc")
	if err == nil || errors.Is(err, ErrRefExists) {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_DeleteRefHitsPathWithoutRefsPrefix(t *testing.T) {
	c, mux := testServer(t)
	hit := false
	mux.HandleFunc("DELETE /repos/o/r/git/refs/gitloop/claims/task-1", func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(204)
	})
	if err := c.DeleteRef(ctx, "refs/gitloop/claims/task-1"); err != nil {
		t.Fatal(err)
	}
	if !hit {
		t.Fatal("handler not hit")
	}
}

func TestGithubClient_DeleteRefMissing(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
	}{
		"404": {404, `{"message":"Not Found"}`},
		"422": {422, `{"message":"Reference does not exist"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, mux := testServer(t)
			mux.HandleFunc("DELETE /repos/o/r/git/refs/x/y", replyWith(tc.status, tc.body))
			if err := c.DeleteRef(ctx, "refs/x/y"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestGithubClient_DeleteRefOther422IsNotErrNotFound(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("DELETE /repos/o/r/git/refs/x/y", replyWith(422, `{"message":"Something else"}`))
	if err := c.DeleteRef(ctx, "refs/x/y"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

const prJSON = `{"number":7,"title":"T","body":"B","state":"closed","merged":true,
	"user":{"login":"alice"},"head":{"ref":"h","sha":"hs"},"base":{"ref":"main"},"node_id":"NODE7"}`

func TestGithubClient_CreatePR(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("POST /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		b := readBody(t, r)
		if b["title"] != "T" || b["body"] != "B" || b["head"] != "h" || b["base"] != "main" {
			t.Errorf("body = %v", b)
		}
		reply(w, 201, prJSON)
	})
	got, err := c.CreatePR(ctx, NewPR{Title: "T", Body: "B", Head: "h", Base: "main"})
	if err != nil || got.Number != 7 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestGithubClient_GetPRMapsFields(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/pulls/7", replyWith(200, prJSON))
	got, err := c.GetPR(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	want := PR{Number: 7, Title: "T", Body: "B", Author: "alice", State: "closed", Merged: true, Head: "h", Base: "main", HeadSHA: "hs"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestGithubClient_FindPRByHead(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != "open" {
			t.Errorf("state = %q", q.Get("state"))
		}
		if q.Get("head") == "o:found" {
			reply(w, 200, `[`+prJSON+`]`)
			return
		}
		reply(w, 200, `[]`)
	})
	got, err := c.FindPRByHead(ctx, "found")
	if err != nil || got == nil || got.Number != 7 {
		t.Fatalf("got %+v, %v", got, err)
	}
	got, err = c.FindPRByHead(ctx, "absent")
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestGithubClient_ListPRFilesPaginatesAndMapsRename(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/pulls/7/files", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			reply(w, 200, `[{"filename":"b"}]`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<http://%s/x?page=2>; rel="next"`, r.Host))
		reply(w, 200, `[{"filename":"new","previous_filename":"old","status":"renamed"}]`)
	})
	got, err := c.ListPRFiles(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Path != "new" || got[0].PreviousPath != "old" || got[1].Path != "b" || got[1].PreviousPath != "" {
		t.Fatalf("got %+v", got)
	}
}

// fileListHandler serves total files, 100 per page, with Link headers.
func fileListHandler(total int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 0 {
			page = 1
		}
		start, end := (page-1)*100, min(page*100, total)
		if end < total {
			w.Header().Set("Link", fmt.Sprintf(`<http://%s/x?page=%d>; rel="next"`, r.Host, page+1))
		}
		var items []string
		for i := start; i < end; i++ {
			items = append(items, fmt.Sprintf(`{"filename":"f%d"}`, i))
		}
		reply(w, 200, "["+strings.Join(items, ",")+"]")
	}
}

func TestGithubClient_ListPRFilesCap(t *testing.T) {
	cases := []struct {
		total   int
		wantErr bool
	}{{2999, false}, {3000, true}}
	for _, tc := range cases {
		t.Run(strconv.Itoa(tc.total), func(t *testing.T) {
			c, mux := testServer(t)
			mux.HandleFunc("GET /repos/o/r/pulls/7/files", fileListHandler(tc.total))
			got, err := c.ListPRFiles(ctx, 7)
			if tc.wantErr {
				if !errors.Is(err, ErrTooManyFiles) || got != nil {
					t.Fatalf("got %d files, err %v", len(got), err)
				}
				return
			}
			if err != nil || len(got) != tc.total {
				t.Fatalf("got %d files, err %v", len(got), err)
			}
		})
	}
}

// serveCommit makes ref resolve to commitSHA, as the Accept header GetCommitSHA1
// sends asks for: a bare SHA, not JSON.
func serveCommit(t *testing.T, mux *http.ServeMux, ref, commitSHA string) {
	t.Helper()
	mux.HandleFunc("GET /repos/o/r/commits/"+ref, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "sha") {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		io.WriteString(w, commitSHA)
	})
}

// serveTree answers one level of the Trees API. Each entry is "mode type name sha".
func serveTree(t *testing.T, mux *http.ServeMux, sha string, entries ...string) {
	t.Helper()
	var items []string
	for _, e := range entries {
		f := strings.Fields(e)
		items = append(items, fmt.Sprintf(`{"mode":%q,"type":%q,"path":%q,"sha":%q}`, f[0], f[1], f[2], f[3]))
	}
	mux.HandleFunc("GET /repos/o/r/git/trees/"+sha, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("recursive") != "" {
			t.Errorf("tree %s requested recursively", sha)
		}
		reply(w, 200, fmt.Sprintf(`{"sha":%q,"truncated":false,"tree":[%s]}`, sha, strings.Join(items, ",")))
	})
}

// forbidContents fails the test if the Contents API is reached for path.
func forbidContents(t *testing.T, mux *http.ServeMux, path string) {
	t.Helper()
	mux.HandleFunc("GET /repos/o/r/contents/"+path, func(w http.ResponseWriter, _ *http.Request) {
		t.Errorf("contents of %s fetched", path)
		reply(w, 200, `{"type":"file","encoding":"base64","content":""}`)
	})
}

func TestGithubClient_GetFile(t *testing.T) {
	c, mux := testServer(t)
	content := base64.StdEncoding.EncodeToString([]byte("hello"))
	serveCommit(t, mux, "main", "c0")
	serveTree(t, mux, "c0", "040000 tree dir t1", "100644 blob other b0")
	serveTree(t, mux, "t1", "100644 blob a.yml b1")
	// The read is pinned to the commit the walk checked, so a branch moving
	// between the two can't swap in a symlink.
	mux.HandleFunc("GET /repos/o/r/contents/dir/a.yml", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ref") != "c0" {
			t.Errorf("ref = %q", r.URL.Query().Get("ref"))
		}
		reply(w, 200, fmt.Sprintf(`{"type":"file","encoding":"base64","content":"%s\n"}`, content))
	})
	got, err := c.GetFile(ctx, "dir/a.yml", "main")
	if err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, missing := range []string{"missing", "dir/missing", "nodir/a.yml", "other/a.yml"} {
		if _, err := c.GetFile(ctx, missing, "main"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v", missing, err)
		}
	}
}

func TestGithubClient_GetFileRefWithSlash(t *testing.T) {
	c, mux := testServer(t)
	serveCommit(t, mux, "release/1.0", "c0")
	serveTree(t, mux, "c0", "100644 blob p b1")
	mux.HandleFunc("GET /repos/o/r/contents/p", replyWith(200, `{"type":"file","encoding":"base64","content":""}`))
	if _, err := c.GetFile(ctx, "p", "release/1.0"); err != nil {
		t.Fatal(err)
	}
}

func TestGithubClient_GetFileRejectsSymlinks(t *testing.T) {
	t.Run("at the file", func(t *testing.T) {
		c, mux := testServer(t)
		serveCommit(t, mux, "main", "c0")
		serveTree(t, mux, "c0", "040000 tree dir t1")
		serveTree(t, mux, "t1", "120000 blob a.yml b1")
		forbidContents(t, mux, "dir/a.yml")
		if _, err := c.GetFile(ctx, "dir/a.yml", "main"); !errors.Is(err, ErrSymlink) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("at the top level", func(t *testing.T) {
		c, mux := testServer(t)
		serveCommit(t, mux, "main", "c0")
		serveTree(t, mux, "c0", "120000 blob a.yml b1")
		forbidContents(t, mux, "a.yml")
		if _, err := c.GetFile(ctx, "a.yml", "main"); !errors.Is(err, ErrSymlink) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("at an intermediate directory", func(t *testing.T) {
		c, mux := testServer(t)
		serveCommit(t, mux, "main", "c0")
		serveTree(t, mux, "c0", "040000 tree top t1")
		serveTree(t, mux, "t1", "120000 blob dir b1")
		forbidContents(t, mux, "top/dir/a.yml")
		if _, err := c.GetFile(ctx, "top/dir/a.yml", "main"); !errors.Is(err, ErrSymlink) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestGithubClient_GetFileLookupErrorsFailClosed(t *testing.T) {
	t.Run("ref lookup", func(t *testing.T) {
		c, mux := testServer(t)
		mux.HandleFunc("GET /repos/o/r/commits/main", replyWith(500, `{"message":"boom"}`))
		forbidContents(t, mux, "a.yml")
		if _, err := c.GetFile(ctx, "a.yml", "main"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("empty ref answer", func(t *testing.T) {
		c, mux := testServer(t)
		serveCommit(t, mux, "main", "")
		forbidContents(t, mux, "a.yml")
		if _, err := c.GetFile(ctx, "a.yml", "main"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("root tree", func(t *testing.T) {
		c, mux := testServer(t)
		serveCommit(t, mux, "main", "c0")
		mux.HandleFunc("GET /repos/o/r/git/trees/c0", replyWith(500, `{"message":"boom"}`))
		forbidContents(t, mux, "a.yml")
		if _, err := c.GetFile(ctx, "a.yml", "main"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("subtree", func(t *testing.T) {
		c, mux := testServer(t)
		serveCommit(t, mux, "main", "c0")
		serveTree(t, mux, "c0", "040000 tree dir t1")
		mux.HandleFunc("GET /repos/o/r/git/trees/t1", replyWith(403, `{"message":"no"}`))
		forbidContents(t, mux, "dir/a.yml")
		if _, err := c.GetFile(ctx, "dir/a.yml", "main"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("truncated tree without the entry is not a missing file", func(t *testing.T) {
		c, mux := testServer(t)
		serveCommit(t, mux, "main", "c0")
		mux.HandleFunc("GET /repos/o/r/git/trees/c0", replyWith(200, `{"sha":"c0","truncated":true,"tree":[]}`))
		forbidContents(t, mux, "a.yml")
		if _, err := c.GetFile(ctx, "a.yml", "main"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestGithubClient_GetFileRejectsNonFiles(t *testing.T) {
	cases := map[string]string{
		"directory": `[{"type":"file","name":"x"}]`,
		"symlink":   `{"type":"symlink","target":"elsewhere"}`,
		"too large": `{"type":"file","encoding":"none","content":""}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			c, mux := testServer(t)
			serveCommit(t, mux, "main", "c0")
			serveTree(t, mux, "c0", "100644 blob p b1")
			mux.HandleFunc("GET /repos/o/r/contents/p", replyWith(200, body))
			if _, err := c.GetFile(ctx, "p", "main"); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestGithubClient_LastCommitForPath(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/commits", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("sha") != "main" {
			t.Errorf("sha = %q", q.Get("sha"))
		}
		if q.Get("path") == "p.yml" {
			reply(w, 200, `[{"sha":"newest"},{"sha":"older"}]`)
			return
		}
		reply(w, 200, `[]`)
	})
	got, err := c.LastCommitForPath(ctx, "p.yml", "main")
	if err != nil || got != "newest" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := c.LastCommitForPath(ctx, "none.yml", "main"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

// The list endpoints return merged_at but not merged, so a mapping that reads
// only "merged" would call every listed PR unmerged.
func TestGithubClient_MergedPRForCommit(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/commits/withmerged/pulls", replyWith(200,
		`[{"number":1,"state":"open"},{"number":2,"state":"closed"},{"number":3,"state":"closed","merged_at":"2026-01-01T00:00:00Z","user":{"login":"alice"}}]`))
	mux.HandleFunc("GET /repos/o/r/commits/unmerged/pulls", replyWith(200, `[{"number":1,"state":"open"}]`))
	mux.HandleFunc("GET /repos/o/r/commits/bad/pulls", replyWith(500, `{"message":"oops"}`))

	got, err := c.MergedPRForCommit(ctx, "withmerged")
	if err != nil || got == nil || got.Number != 3 || !got.Merged || got.Author != "alice" {
		t.Fatalf("got %+v, %v", got, err)
	}
	got, err = c.MergedPRForCommit(ctx, "unmerged")
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err = c.MergedPRForCommit(ctx, "bad"); err == nil {
		t.Fatal("expected error")
	}
}

func TestGithubClient_IsTeamMember(t *testing.T) {
	cases := []struct {
		name         string
		teamStatus   int
		memberStatus int
		memberBody   string
		want         bool
		wantErr      bool
	}{
		{"active", 200, 200, `{"state":"active"}`, true, false},
		{"pending invite is not a member", 200, 200, `{"state":"pending"}`, false, false},
		{"not a member", 200, 404, `{"message":"Not Found"}`, false, false},
		// GitHub also answers 404 on memberships for a team the token can't see.
		{"team invisible", 404, 404, `{"message":"Not Found"}`, false, true},
		{"team forbidden", 403, 404, `{"message":"Not Found"}`, false, true},
		{"membership forbidden", 200, 403, `{"message":"Forbidden"}`, false, true},
		{"membership server error", 200, 500, `{"message":"oops"}`, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, mux := testServer(t)
			mux.HandleFunc("GET /orgs/org/teams/slug", replyWith(tc.teamStatus, `{"message":"m","slug":"slug"}`))
			mux.HandleFunc("GET /orgs/org/teams/slug/memberships/alice", replyWith(tc.memberStatus, tc.memberBody))
			got, err := c.IsTeamMember(ctx, "org", "slug", "alice")
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func TestGithubClient_IsRequiredCheck(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		want    bool
		wantErr bool
	}{
		{"in contexts", 200, `{"contexts":["gitloop/audit"]}`, true, false},
		{"in checks", 200, `{"checks":[{"context":"gitloop/audit"}]}`, true, false},
		{"absent", 200, `{"contexts":["gitloop/audit-x"],"checks":[{"context":"other"}]}`, false, false},
		{"branch not protected", 404, `{"message":"Branch not protected"}`, false, false},
		{"status checks not enabled", 404, `{"message":"Required status checks not enabled"}`, false, false},
		{"branch or permission 404", 404, `{"message":"Not Found"}`, false, true},
		{"forbidden", 403, `{"message":"Resource not accessible by integration"}`, false, true},
		{"server error", 500, `{"message":"oops"}`, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, mux := testServer(t)
			mux.HandleFunc("GET /repos/o/r/branches/main/protection/required_status_checks", replyWith(tc.status, tc.body))
			got, err := c.IsRequiredCheck(ctx, "main", "gitloop/audit")
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func TestGithubClient_EnableAutoMerge(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/pulls/7", replyWith(200, prJSON))
	var auth string
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		b := readBody(t, r)
		if q, _ := b["query"].(string); !strings.Contains(q, "enablePullRequestAutoMerge") {
			t.Errorf("query = %v", b["query"])
		}
		if vars, _ := b["variables"].(map[string]any); vars["id"] != "NODE7" || vars["head"] != "abc123" {
			t.Errorf("variables = %v", b["variables"])
		}
		reply(w, 200, `{"data":{"enablePullRequestAutoMerge":{"clientMutationId":null}}}`)
	})
	if err := c.EnableAutoMerge(ctx, 7, "abc123"); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer test-token" {
		t.Fatalf("GraphQL not sent through the authenticated client: %q", auth)
	}
}

// GraphQL reports failure with HTTP 200 and an errors array.
func TestGithubClient_EnableAutoMergeGraphQLError(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/pulls/7", replyWith(200, prJSON))
	mux.HandleFunc("POST /graphql", replyWith(200, `{"data":null,"errors":[{"message":"auto-merge disabled"}]}`))
	err := c.EnableAutoMerge(ctx, 7, "abc123")
	if err == nil || !strings.Contains(err.Error(), "auto-merge disabled") {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_EnableAutoMergeMissingPR(t *testing.T) {
	c, _ := testServer(t)
	if err := c.EnableAutoMerge(ctx, 7, "abc123"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_ListLabelsPaginates(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/labels", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("per_page"); got != "100" {
			t.Errorf("per_page = %q", got)
		}
		if r.URL.Query().Get("page") == "2" {
			reply(w, 200, `[{"name":"b"}]`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/o/r/labels?page=2>; rel="next"`, r.Host))
		reply(w, 200, `[{"name":"a"}]`)
	})
	got, err := c.ListLabels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[a b]" {
		t.Fatalf("labels = %v", got)
	}
}

func TestGithubClient_ListLabelsPropagatesLaterPageError(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r/labels", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			reply(w, 500, `{"message":"boom"}`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/o/r/labels?page=2>; rel="next"`, r.Host))
		reply(w, 200, `[{"name":"a"}]`)
	})
	if got, err := c.ListLabels(ctx); err == nil {
		t.Fatalf("labels = %v, want error", got)
	}
}

func TestGithubClient_ActionsEventPolicies(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r", replyWith(200, `{"private":false,"visibility":"public"}`))
	// Shapes from GitHub's real responses in the live-run sandbox: the list
	// omits conditions and rules, which only the per-policy read returns.
	mux.HandleFunc("GET /repos/o/r/actions/policies", func(w http.ResponseWriter, r *http.Request) {
		host := "http://" + r.Host
		reply(w, 200, strings.ReplaceAll(`{"total_count":2,"policies":[
			{"id":29455,"name":"gitloop audit and spawn","source_type":"Repository","enforcement":"active",
			 "_links":{"self":{"href":"HOST/repos/o/r/actions/policies/29455"}}},
			{"id":2,"name":"actors","source_type":"Organization","enforcement":"evaluate",
			 "_links":{"self":{"href":"HOST/orgs/o/actions/policies/2"}}}]}`, "HOST", host))
	})
	mux.HandleFunc("GET /repos/o/r/actions/policies/29455", replyWith(200, `{"id":29455,"name":"gitloop audit and spawn",
		"enforcement":"active","conditions":{"workflow_path":{"exclude":[],"include":[".github/workflows/gitloop.yml"]}},
		"rules":[{"type":"restrict_action_events","parameters":{"allowed_events":["pull_request_target","push"]}}]}`))
	mux.HandleFunc("GET /orgs/o/actions/policies/2", replyWith(200, `{"id":2,"name":"actors","enforcement":"evaluate",
		"rules":[{"type":"restrict_actions_actors","parameters":{"allowed_actors":[{"id":1,"type":"Team"}]}}]}`))
	got, err := c.ActionsEventPolicies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Private || len(got.Policies) != 2 {
		t.Fatalf("got %+v", got)
	}
	p := got.Policies[0]
	if p.Name != "gitloop audit and spawn" || !p.Active || !p.HasEventRule ||
		strings.Join(p.Include, ",") != ".github/workflows/gitloop.yml" || len(p.Exclude) != 0 ||
		strings.Join(p.AllowedEvents, ",") != "pull_request_target,push" {
		t.Errorf("policy 0: %+v", p)
	}
	if q := got.Policies[1]; q.Name != "actors" || q.Active || q.HasEventRule || len(q.Include) != 0 {
		t.Errorf("policy 1: %+v", q)
	}
}

func TestGithubClient_ActionsEventPoliciesUnreadablePolicy(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r", replyWith(200, `{"private":false}`))
	mux.HandleFunc("GET /repos/o/r/actions/policies", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, `{"total_count":1,"policies":[{"id":7,"_links":{"self":{"href":"http://`+r.Host+`/orgs/o/actions/policies/7"}}}]}`)
	})
	mux.HandleFunc("GET /orgs/o/actions/policies/7", replyWith(403, `{"message":"Must be an organization admin"}`))
	if _, err := c.ActionsEventPolicies(context.Background()); err == nil || !strings.Contains(err.Error(), "organization admin") {
		t.Fatalf("err = %v", err)
	}
}

func TestGithubClient_ActionsEventPoliciesPrivate(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r", replyWith(200, `{"private":true,"visibility":"private"}`))
	mux.HandleFunc("GET /repos/o/r/actions/policies", replyWith(200, `{"total_count":0,"policies":[]}`))
	got, err := c.ActionsEventPolicies(context.Background())
	if err != nil || !got.Private {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestGithubClient_ActionsEventPoliciesForbidden(t *testing.T) {
	c, mux := testServer(t)
	mux.HandleFunc("GET /repos/o/r", replyWith(200, `{"private":false}`))
	mux.HandleFunc("GET /repos/o/r/actions/policies", replyWith(403, `{"message":"Must have admin rights to Repository."}`))
	if _, err := c.ActionsEventPolicies(context.Background()); err == nil || !strings.Contains(err.Error(), "admin rights") {
		t.Fatalf("err = %v", err)
	}
}
