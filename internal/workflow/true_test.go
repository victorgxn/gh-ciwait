package workflow

import "testing"

// Two commands on one line that work in different places.
func TestFolderOfAChain(t *testing.T) {
	for _, run := range []string{"pnpm -C web test && pnpm -C api test", "npm --prefix web test && go test ./...", "make -C web test; make lint"} {
		if got := folder("", run); got != "" {
			t.Errorf("%q works in %q", run, got)
		}
	}
}

// Nobody can tell from here where a local action works.
func TestFolderWithALocalAction(t *testing.T) {
	w, err := Parse("ci.yml", []byte("on: pull_request\njobs:\n  a:\n    runs-on: x\n    steps: [{uses: ./.github/actions/verify}, {run: go test ./..., working-directory: api}]\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Jobs[0].Folder(); got != "" {
		t.Errorf("works in %q", got)
	}
}
