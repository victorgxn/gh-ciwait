package workflow

import (
	"regexp"
	"strings"
)

// Kind says what a step is for. The advice depends on it: a slow install wants a cache, slow tests want shards.
type Kind uint8

const (
	Work  Kind = iota // anything not recognised below
	Setup             // getting the machine ready: checkout, tools, dependencies, caches
	Build
	Test
	Lint // checks that don't run the code: linters, types, formatting
	Post // clean-up after the job's own steps, such as saving a cache
)

func (k Kind) String() string {
	return [...]string{"other work", "setup", "build", "tests", "lint", "clean-up"}[k]
}

// Check reports whether the step only judges the code, so nothing after it uses what it made.
func (k Kind) Check() bool { return k == Test || k == Lint }

func words(w string) *regexp.Regexp { return regexp.MustCompile(`(?i)\b(?:` + w + `)\b`) }

var (
	setupAction = regexp.MustCompile(`(?i)checkout|setup|set-up|cache|login|configure|/auth|download-artifact|toolchain|install|mise|harden-runner|tailscale|free-disk-space|create-github-app-token|changed-files|paths-filter`)
	buildAction = regexp.MustCompile(`(?i)build|goreleaser|docker/bake|compile`)
	lintAction  = regexp.MustCompile(`(?i)lint|reviewdog|pre-commit|typos|codeql|clippy|shellcheck|spell|prettier|ruff|trufflehog|gitleaks|semgrep|zizmor`)
	testAction  = regexp.MustCompile(`(?i)cypress-io|playwright|/test|chromatic`)
	tellAction  = regexp.MustCompile(`(?i)upload|report|publish|comment|notify|slack`)

	testWord  = words(`tests?|testing|unittests?|specs?|e2e|cypress|jest|vitest|pytest|mocha|karma|rspec|phpunit|pest|minitest|tox|nox|ctest|nextest|bench(?:mark)?s?|integration|smoke|fuzz(?:ing)?|hurl`)
	lintWord  = words(`lint\w*|eslint|stylelint|type-?check\w*|types|tsc|format|formatting|fmt|prettier|clippy|ruff|mypy|pyright|black|isort|flake8|pylint|rubocop|biome|oxlint|golangci\S*|knip|depcheck|actionlint|shellcheck|hadolint|typos|spell\w*|cspell|pre-commit|vet|staticcheck|cargo (?:\w+ )?check|zizmor|tflint|checkstyle|spotless\w*|ktlint|detekt|swiftlint|swiftformat|scalafmt|phpstan|psalm|phpcs|credo|dialyzer|static analysis`)
	buildWord = words(`builds?|building|compil\w+|codegen|generate|assemble|transpile|webpack|buildx|bake`)
	tellWord  = words(`coverage|reports?|summary|changelog|release notes|badges?`)
	// What a step with such a name says about tests or builds is what it reads or passes on.
	carryWord = regexp.MustCompile(`(?i)^(?:upload|publish|save|store|archive|report|comment|collect|merge|notify|post|send|summar|(?:find|resolve|classify|fail|hold|choose|select|compute|determine|decide|calculate|read|list|extract|record|plan|describe|detect (?:\w+ )?chang\w+|create (?:an? )?(?:\w+ )?(?:issue|comment|pull request|pr|changeset))\b)`)
	setupWord = regexp.MustCompile(`(?i)^(?:\(.*?\) )?(?:tests? (?:setup|dep\w*|env\w*|fixtures?|data|databases?|db|images?|services?)$|set ?-?up|set|install|restore|cache|check ?out|log ?in|configure|prepare|bootstrap|initiali[sz]e|start|(?:pre-?)?pull|download|enable|fetch|wait for|use |get |free |seed|migrate|reset|create env|(?:create|load) (?:the |an? )?(?:tests? )?(?:db|databases?|schema|data|fixtures?|users?|images?|env\w*|secrets?)\b)`)
	makeWord  = regexp.MustCompile(`(?i)^(?:re-?)?(?:build|compile|generate|create|bundle|transpile)\b`)
	alsoWord  = regexp.MustCompile(`(?i)\b(?:and|then|run)\b|[&+,]`)
	runsTests = regexp.MustCompile(`(?i)\b(?:run|execute)\b|(?:\band|\bthen|[&+]) (?:the )?(?:\w+ )?tests?$`)
	lead      = regexp.MustCompile(`^(?:[^/]{1,30} / )?[^\pL\pN(]*`) // what comes before the first word: a heading, a picture

	installLine = regexp.MustCompile(`(?i)^(?:sudo (?:-\S+ )*)?(?:\w+=\S+ )*(?:` + strings.Join([]string{
		`npm (?:ci|i|install)\b`, `yarn(?: install)?(?: -\S+)*$`, `yarn workspaces focus\b`, `pnpm (?:--?\S+ (?:\S+ )?)*?(?:i|install|fetch)\b`,
		`bun (?:i|install)\b`, `deno install\b`, `(?:python3? -m )?pip3? install\b`, `python3? -m venv\b`,
		`uv (?:sync|venv|lock|pip install|python install|tool install)\b`, `poetry (?:install|config)\b`, `pdm (?:install|sync)\b`,
		`pipenv (?:install|sync)\b`, `pipx install\b`, `hatch env create\b`, `bundle (?:install|config)\b`, `gem install\b`, `composer install\b`,
		`cargo (?:fetch|install|binstall)\b`, `rustup\b`, `go (?:mod download|install|get)\b`, `\S*mvnw? .*dependency:\S+`,
		`\S*gradlew? .*dependencies\b`, `mix (?:deps\.get|local\.\w+)\b`, `(?:flutter|dart) pub get\b`, `(?:dotnet|nuget) restore\b`,
		`apt(?:-get)? `, `apk add\b`, `dnf `, `yum `, `brew `, `choco `, `winget `, `corepack\b`, `nvm\b`, `asdf\b`, `mise (?:install|use|trust)\b`,
		`(?:npx |pnpm (?:exec |dlx )?|yarn |bunx )?playwright install\b`, `(?:npx )?cypress install\b`, `docker (?:login|pull|compose pull)\b`, `curl .*\|`, `pod install\b`,
	}, "|") + `)`)
	idleLine = regexp.MustCompile(`^(?:#|echo\b|printf\b|cd |mkdir |cp |mv |rm |ls\b|cat |export |set |source |\. |pwd\b|chmod |chown |touch |true$|fi$|else$|elif |then$|if |done$|for |while |do$|env$|printenv|[{}\[]|test -\w |\w+=\S*$|date\b|sleep |\S+ (?:-v|-V|--version|version)$|git (?:config|fetch|submodule|lfs|checkout|status|rev-parse|describe|log)\b|tar |unzip |which |uname|df |free )`)
	joined   = regexp.MustCompile(`&&|\|\||;`)
	heredoc  = regexp.MustCompile(`<<-?\s*\\?(?:"(\w+)"|'(\w+)'|(\w+))`)

	// What a command is given says little about what it does: `docker compose -f test.yml up` runs no tests.
	given    = regexp.MustCompile(`(?i)(?:^|\s)(?:\w+=\S*|(?:--(?:env|environment|mode|file|config|project|filter|workspace|scope|cwd|dir|directory|prefix|package|build)|-[fFCwp])[= ]\S+)`)
	goal     = regexp.MustCompile(`(?i)\s--targets?[= ]([\w:,-]+)`) // Nx's name for a task
	flag     = regexp.MustCompile(`\s--[\w-]+(?:=\S*)?`)
	value    = regexp.MustCompile(`\$\{\{.*?\}\}`)
	looks    = regexp.MustCompile(`(?i)\bdocker (?:buildx (?:imagetools|inspect|ls|du)|image inspect|inspect|manifest)\b`)
	images   = regexp.MustCompile(`(?i)\bdocker (?:image |buildx )?(?:build|bake)\b`)
	composes = regexp.MustCompile(`(?i)\bdocker[ -]compose\b.*\s(?:up|build|pull|create|start|config|down|stop|rm|ps|logs|cp|wait)\b`)
	inImage  = regexp.MustCompile(`(?i)--target[= ]\S*(?:test|lint|check)`) // the checks run as part of the build
	attached = regexp.MustCompile(`--exit-code-from|--abort-on-container`)
	// Tasks are often called by what they do and then to what: build:test, db:test:prepare, generate-types.
	makeTask  = regexp.MustCompile(`(?i)(?:^|\s)(?:(?:pre-?|re-?)?(?:build|compile|generate|gen|codegen|typegen)(?:[-:_]\S*)?|bundle[-:_]\S+|bundle$)(?:\s|$)`)
	readyTask = regexp.MustCompile(`(?i)(?:^|\s)(?:(?:setup|prepare|bootstrap|start|seed|migrate|reset|install|download|pull)(?:[-:_]\S*)?|tests?[-:_](?:setup|prepare|deps?|env|db|fixtures?|data|services?|up)|db:\S+|prisma (?:migrate|db) \S+)(?:\s|$)`)
	emits     = regexp.MustCompile(`(?i)(?:^|[\s/])(?:vue-)?(?:tsc|tsgo)(?:\s|$)`)
	noEmit    = regexp.MustCompile(`(?i)--noemit\b`)
	actionRef = regexp.MustCompile(`^(?:\./|[\w.-]+/)[\w./-]+(?:@\S+)?$`)
)

// classify says what a step is for from its definition; name, uses and run may each be empty. makes is for a check that
// also builds something, which the steps after it may use.
func classify(name, uses, run string) (k Kind, makes bool) {
	if uses != "" {
		uses, _, _ = strings.Cut(uses, "@")
		switch {
		case carryWord.MatchString(name), tellAction.MatchString(uses):
			return Work, false
		case strings.HasSuffix(uses, "codeql-action/init"):
			return Setup, false
		case strings.HasSuffix(uses, "codeql-action/autobuild"):
			return Build, false
		case setupAction.MatchString(uses):
			return Setup, false
		case testAction.MatchString(uses):
			return Test, false
		case lintAction.MatchString(uses):
			return Lint, false
		case buildAction.MatchString(uses):
			return Build, false
		}
		return byName(name)
	}
	found, types, other, until := map[Kind]int{}, 0, 0, ""
	for _, l := range strings.Split(strings.ReplaceAll(run, "\\\n", " "), "\n") {
		if until != "" { // text for a file or for another program
			if strings.TrimSpace(l) == until {
				until = ""
			}
			continue
		}
		if m := heredoc.FindStringSubmatch(l); m != nil {
			until = m[1] + m[2] + m[3]
		}
		for _, part := range joined.Split(l, -1) {
			switch part = strings.TrimSpace(part); {
			case part == "" || idleLine.MatchString(part):
			case installLine.MatchString(part):
				found[Setup]++
			case emits.MatchString(part) && !noEmit.MatchString(part):
				types++
			default:
				if k := command(part); k == Work {
					other++
				} else {
					found[k]++
				}
			}
		}
	}
	builds := found[Build] > 0
	if found[Setup] > 0 && other+types+found[Build]+found[Lint]+found[Test] == 0 {
		return Setup, false
	}
	switch k, makes := byName(name); {
	case k.Check() && builds && other+types+found[Lint]+found[Test] == 0:
		return Build, false // whatever it is called, it only builds
	case k != Work:
		return k, k.Check() && (makes || builds)
	case carryWord.MatchString(clean(name)) || tellWord.MatchString(name):
		return Work, false
	case found[Test] > 0:
		return Test, builds || types > 0
	case found[Lint] > 0:
		return Lint, builds || types > 0
	case builds || types > 0: // without --noEmit, the compiler writes what it compiled, unless its settings say otherwise
		return Build, false
	}
	return Work, false
}

// command says what one command is for.
func command(c string) Kind {
	if composes.MatchString(c) {
		if attached.MatchString(c) { // the step ends as a container does: these are its checks
			return Test
		}
		return Setup
	}
	if strings.Contains(c, "--no-run") {
		return Build
	}
	switch {
	case looks.MatchString(c):
		return Work
	case images.MatchString(c) && inImage.MatchString(c):
		return Test
	case images.MatchString(c):
		return Build
	}
	if c = value.ReplaceAllString(c, "x"); !strings.Contains(c, "node --test") {
		c = goal.ReplaceAllString(c, " $1 ")
		c = flag.ReplaceAllString(given.ReplaceAllString(c, " "), " ")
	}
	makes, readies := makeTask.MatchString(c), readyTask.MatchString(c)
	c = readyTask.ReplaceAllString(makeTask.ReplaceAllString(c, " "), " ")
	switch k := byText(c); {
	case k != Work:
		return k
	case makes:
		return Build
	case readies:
		return Setup
	}
	return Work
}

func byText(s string) Kind {
	switch {
	case testWord.MatchString(s):
		return Test
	case lintWord.MatchString(s):
		return Lint
	case buildWord.MatchString(s) && !tellWord.MatchString(s):
		return Build
	}
	return Work
}

func clean(name string) string { return strings.TrimPrefix(name, lead.FindString(name)) }

func byName(full string) (k Kind, makes bool) {
	name := clean(full)
	if name == "" {
		return Work, false
	}
	switch builds := makeWord.MatchString(name); {
	case carryWord.MatchString(name), builds && tellWord.MatchString(name):
		return Work, false
	case setupWord.MatchString(name) && !(runsTests.MatchString(name) && testWord.MatchString(name)):
		return Setup, false
	case builds && !alsoWord.MatchString(name):
		if k = byText(name); k.Check() {
			k = Build // it makes what the check needs
		}
		return k, false
	}
	k = byText(full)
	return k, k.Check() && buildWord.MatchString(name)
}

// KindOf says what a step is for from the name GitHub shows, when no definition is at hand.
func KindOf(shown string) Kind {
	switch shown {
	case "Set up job", "Initialize containers", "Set up runner":
		return Setup
	case "Complete job", "Stop containers":
		return Post
	}
	if strings.HasPrefix(shown, "Post ") {
		return Post
	}
	if what, ok := strings.CutPrefix(shown, "Run "); ok {
		uses, run := "", what
		if actionRef.MatchString(what) && strings.Contains(what, "@") {
			uses, run = what, ""
		}
		k, _ := classify("", uses, run)
		return k
	}
	k, _ := byName(shown)
	return k
}
