package workflow

import "testing"

func TestFolderOfAStep(t *testing.T) {
	for _, c := range []struct{ dir, run, want string }{
		{"", "npm test", ""},
		{"web", "npm test", "web"},
		{"./web/", "npm test", "web"},
		{"", "cd api && go test ./...", "api"},
		{"", "set -e\n# the server\ncd api\ngo test ./...", "api"},
		{"apps", "cd api\ngo test ./...", "apps/api"},
		{"", "cd api && go test ./...\ncd ../web && npm test", ""},
		{"", "npm ci\ncd api && go test ./...", ""}, // it starts at the top
		{"", "(cd api && go vet ./...) && (cd web && npx tsc)", ""},
		{"", "pnpm --dir web test", "web"},
		{"", "make -C api test\nmake -C api lint", "api"},
		{"", "make -C api test\nmake lint", ""},
		{"", "go -C api test ./...", "api"},
		{"${{ matrix.app }}", "npm test", ""},
		{"api", "cd ..\nnpm test", ""},
		{"/tmp/x", "npm test", ""},
		{"", "cd $HOME && ls", ""},
	} {
		if got := folder(c.dir, c.run); got != c.want {
			t.Errorf("%q in %q: %q, want %q", c.run, c.dir, got, c.want)
		}
	}
}

func TestFolderOfAJob(t *testing.T) {
	const file = `
on: pull_request
defaults: {run: {working-directory: api}}
jobs:
  api:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: actions/setup-go@v7
        with: {go-version-file: api/go.mod}
      - run: go build ./...
      - run: go test ./...
      - uses: actions/upload-artifact@v6
        with: {path: api/out}
      - run: echo done >> "$GITHUB_STEP_SUMMARY"
        working-directory: .
  web:
    runs-on: ubuntu-latest
    defaults: {run: {working-directory: apps/web}}
    steps:
      - run: npm ci
        working-directory: .
      - run: npm run build
      - run: npm test
        working-directory: apps/web/unit
  both:
    runs-on: ubuntu-latest
    steps:
      - run: go test ./...
      - run: npm test
        working-directory: apps/web
  top:
    runs-on: ubuntu-latest
    steps:
      - run: go vet ./...
      - run: ./check.sh
        working-directory: .
  lint:
    runs-on: ubuntu-latest
    steps:
      - uses: golangci/golangci-lint-action@v9
        with: {working-directory: api}
  image:
    runs-on: ubuntu-latest
    steps:
      - uses: docker/build-push-action@v7
        with: {context: ./api}
      - uses: docker/build-push-action@v7
`
	w, err := Parse("ci.yml", []byte(file), nil)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"api": "api", "web": "apps/web", "both": "", "top": "", "lint": "api", "image": ""} {
		if got := w.Job(id).Folder(); got != want {
			t.Errorf("%s works in %q, want %q", id, got, want)
		}
	}
}
