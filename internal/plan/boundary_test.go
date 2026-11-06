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
