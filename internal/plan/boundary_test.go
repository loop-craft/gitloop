package plan

import (
	"reflect"
	"testing"
)

func TestCheckBoundary(t *testing.T) {
	spec := []string{"apps/web/src/routes/onboarding/**", "packages/ui/src/components/stepper/**"}
	cases := []struct {
		name    string
		allowed []string
		files   []ChangedFile
		want    []string
	}{
		{"in bounds", spec, []ChangedFile{{Path: "apps/web/src/routes/onboarding/a.ts"}}, nil},
		{"out of bounds", spec, []ChangedFile{{Path: "apps/api/x.go"}}, []string{"apps/api/x.go"}},
		{"rename from out of bounds", spec, []ChangedFile{{
			Path: "apps/web/src/routes/onboarding/a.ts", PreviousPath: "apps/api/old.go"}}, []string{"apps/api/old.go"}},
		{"rename within bounds", spec, []ChangedFile{{
			Path: "apps/web/src/routes/onboarding/b.ts", PreviousPath: "apps/web/src/routes/onboarding/a.ts"}}, nil},
		{"plans dir always violates", []string{"**"}, []ChangedFile{{Path: ".gitloop/plans/decision-1.yml"}}, []string{".gitloop/plans/decision-1.yml"}},
		{"plans dir previous path violates", []string{"**"}, []ChangedFile{{
			Path: "x.txt", PreviousPath: ".gitloop/plans/decision-1.yml"}}, []string{".gitloop/plans/decision-1.yml"}},
		{"repo config always violates", []string{"**"}, []ChangedFile{{Path: ".gitloop/config.yml"}}, []string{".gitloop/config.yml"}},
		{"anything under .gitloop violates", []string{".gitloop/**"}, []ChangedFile{{Path: ".gitloop/other/x"}}, []string{".gitloop/other/x"}},
		{".gitloop replaced by a file violates", []string{"**"}, []ChangedFile{{Path: ".gitloop"}}, []string{".gitloop"}},
		{"workflow always violates", []string{"**"}, []ChangedFile{{Path: ".github/workflows/gitloop.yml"}}, []string{".github/workflows/gitloop.yml"}},
		{"workflow allowed by name violates", []string{".github/workflows/gitloop.yml"}, []ChangedFile{{Path: ".github/workflows/gitloop.yml"}}, []string{".github/workflows/gitloop.yml"}},
		{"new nested workflow violates", []string{"**"}, []ChangedFile{{Path: ".github/workflows/sub/x.yml"}}, []string{".github/workflows/sub/x.yml"}},
		{"rename out of .gitloop violates", []string{"**"}, []ChangedFile{{
			Path: "x.yml", PreviousPath: ".gitloop/config.yml"}}, []string{".gitloop/config.yml"}},
		{"rename out of workflows violates", []string{"**"}, []ChangedFile{{
			Path: "x.yml", PreviousPath: ".github/workflows/gitloop.yml"}}, []string{".github/workflows/gitloop.yml"}},
		{"rename into workflows violates", []string{"**"}, []ChangedFile{{
			Path: ".github/workflows/x.yml", PreviousPath: "x.yml"}}, []string{".github/workflows/x.yml"}},
		{"similar names stay allowed", []string{"**"}, []ChangedFile{
			{Path: ".gitloopish/x"}, {Path: "docs/.gitloop/x"}, {Path: ".github/CODEOWNERS"}, {Path: ".github/workflows-old/x"}}, nil},
		{"mixed", spec, []ChangedFile{
			{Path: "apps/web/src/routes/onboarding/a.ts"}, {Path: "README.md"}}, []string{"README.md"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckBoundary(tc.allowed, tc.files)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}
