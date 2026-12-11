package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSemver(t *testing.T) {
	for s, want := range map[string]bool{
		"v0.52.0": true, "v1.2.3": true, "v0.52": false, "0.52.0": false,
		"v0.52.0-rc1": false, "v01.2.3": false, "v1.2.x": false, "": false,
	} {
		if _, ok := parseSemver(s); ok != want {
			t.Errorf("parseSemver(%q) ok=%v, want %v", s, ok, want)
		}
	}
}

func TestHighest(t *testing.T) {
	tags := []string{"v0.9.0", "v0.52.0", "v0.10.0", "lineedit/v0.2.0", "cmd/wctr/v0.4.0", "cmd/wctr/v0.10.0", "v0.53.0-rc1"}
	if v, ok := highest(tags, ""); !ok || v.String() != "v0.52.0" {
		t.Errorf("engine highest = %v %v", v, ok)
	}
	if v, ok := highest(tags, "cmd/wctr/"); !ok || v.String() != "v0.10.0" {
		t.Errorf("wctr highest = %v %v", v, ok)
	}
	if _, ok := highest(tags, "nothing/"); ok {
		t.Error("found a tag under an absent prefix")
	}
}

func TestEngineRequirement(t *testing.T) {
	for name, tc := range map[string]struct {
		gomod string
		want  string
		err   bool
	}{
		"block":    {"module x\n\nrequire (\n\tgithub.com/a/b v1.0.0\n\t" + enginePath + " v0.52.0\n)\n", "v0.52.0", false},
		"single":   {"module x\nrequire " + enginePath + " v0.39.0 // indirect\n", "v0.39.0", false},
		"missing":  {"module x\nrequire github.com/a/b v1.0.0\n", "", true},
		"pseudo":   {"module x\nrequire " + enginePath + " v0.0.0-2020\n", "", true},
		"commeted": {"module x\n// " + enginePath + " v0.1.0\n", "", true},
	} {
		v, err := engineRequirement(tc.gomod)
		if (err != nil) != tc.err || (!tc.err && v.String() != tc.want) {
			t.Errorf("%s: got %v, %v", name, v, err)
		}
	}
}

func TestLag(t *testing.T) {
	v := func(s string) semver { x, _ := parseSemver(s); return x }
	for _, tc := range []struct {
		have, latest string
		max          int
		fail         bool
	}{
		{"v0.52.0", "v0.52.0", 1, false},
		{"v0.51.0", "v0.52.1", 1, false},
		{"v0.50.9", "v0.52.0", 1, true},
		{"v0.32.0", "v0.52.0", 1, true},
		{"v0.50.0", "v0.52.0", 2, false},
		{"v0.99.0", "v1.0.0", 1, true},
		{"v0.60.0", "v0.52.0", 1, false},
	} {
		err := checkLag("x", v(tc.have), v(tc.latest), tc.max)
		if (err != nil) != tc.fail {
			t.Errorf("%s vs %s max %d: err=%v", tc.have, tc.latest, tc.max, err)
		}
	}
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func writeWctr(t *testing.T, dir, engine string) {
	t.Helper()
	p := filepath.Join(dir, "cmd", "wctr")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	gomod := "module " + enginePath + "/cmd/wctr\n\ngo 1.27\n\nrequire " + enginePath + " " + engine + "\n"
	if err := os.WriteFile(filepath.Join(p, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRunIncident replays the incident: the source is bumped on main but the
// released cmd/wctr tag still requires the old engine.
func TestRunIncident(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeWctr(t, dir, "v0.32.0")
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "commit", "-q", "-m", "wctr v0.4.0")
	mustGit(t, dir, "tag", "cmd/wctr/v0.4.0")
	mustGit(t, dir, "tag", "v0.52.0")
	writeWctr(t, dir, "v0.52.0")
	mustGit(t, dir, "commit", "-q", "-a", "-m", "bump")

	var out bytes.Buffer
	if err := run(dir, false, 1, &out); err != nil {
		t.Errorf("source check failed on a bumped go.mod: %v", err)
	}
	err := run(dir, true, 1, &out)
	if err == nil || !strings.Contains(err.Error(), "cmd/wctr/v0.4.0") || !strings.Contains(err.Error(), "v0.32.0") {
		t.Fatalf("release check did not name the stale tag: %v", err)
	}
	mustGit(t, dir, "tag", "cmd/wctr/v0.5.0")
	if err := run(dir, true, 1, &out); err != nil {
		t.Errorf("release check failed after tagging: %v", err)
	}
}

func TestRunSourceLag(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeWctr(t, dir, "v0.39.0")
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "commit", "-q", "-m", "x")
	mustGit(t, dir, "tag", "v0.52.0")
	if err := run(dir, false, 1, &bytes.Buffer{}); err == nil {
		t.Error("source lag of 13 minors passed")
	}
}

func TestRunNoTags(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	if err := run(dir, false, 1, &bytes.Buffer{}); err == nil {
		t.Error("a repository without tags passed")
	}
}

func TestMainArgs(t *testing.T) {
	code := -1
	osExit = func(c int) { code = c }
	defer func() { osExit = os.Exit }()
	old := os.Args
	defer func() { os.Args = old }()
	for _, args := range [][]string{{"wctrlag", "-bogus"}, {"wctrlag", "-max", "x"}, {"wctrlag", "-repo"}} {
		code = -1
		os.Args = args
		main()
		if code != 2 {
			t.Errorf("%v exit %d, want 2", args, code)
		}
	}
}

func wantErr(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Errorf("error %v, want one containing %q", err, substr)
	}
}

func TestOrderingAcrossMajors(t *testing.T) {
	if !(semver{0, 9, 0}).less(semver{1, 0, 0}) || (semver{1, 0, 0}).less(semver{0, 9, 0}) {
		t.Error("a major does not outrank a minor")
	}
	if !(semver{1, 1, 0}).less(semver{1, 2, 0}) || (semver{1, 2, 0}).less(semver{1, 1, 0}) {
		t.Error("minor order wrong")
	}
	if !(semver{1, 1, 1}).less(semver{1, 1, 2}) || (semver{1, 1, 2}).less(semver{1, 1, 1}) {
		t.Error("patch order wrong")
	}
	if lag := lagMinors(semver{1, 0, 0}, semver{0, 52, 0}); lag != 0 {
		t.Errorf("a newer major lags by %d", lag)
	}
	if lag := lagMinors(semver{0, 40, 0}, semver{0, 52, 0}); lag != 12 {
		t.Errorf("lag %d, want 12", lag)
	}
}

func TestRunErrors(t *testing.T) {
	notRepo := t.TempDir()
	wantErr(t, run(notRepo, false, 1, &bytes.Buffer{}), "git tag --list")

	// tags, but no cmd/wctr/go.mod
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	mustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "x")
	mustGit(t, dir, "tag", "v0.52.0")
	wantErr(t, run(dir, false, 1, &bytes.Buffer{}), "go.mod")

	// a go.mod that does not require the engine
	if err := os.MkdirAll(filepath.Join(dir, "cmd", "wctr"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmd", "wctr", "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantErr(t, run(dir, false, 1, &bytes.Buffer{}), "does not require")

	// release check: no cmd/wctr tag, a tag without go.mod, a tag whose go.mod lacks the engine
	writeWctr(t, dir, "v0.52.0")
	wantErr(t, run(dir, true, 1, &bytes.Buffer{}), "no cmd/wctr/vX.Y.Z tag")
	mustGit(t, dir, "tag", "cmd/wctr/v0.1.0") // commit without cmd/wctr/go.mod
	wantErr(t, run(dir, true, 1, &bytes.Buffer{}), "git show")
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "commit", "-q", "-m", "wctr")
	if err := os.WriteFile(filepath.Join(dir, "cmd", "wctr", "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "commit", "-q", "-a", "-m", "no engine")
	mustGit(t, dir, "tag", "cmd/wctr/v0.2.0")
	writeWctr(t, dir, "v0.52.0")
	wantErr(t, run(dir, true, 1, &bytes.Buffer{}), "cmd/wctr/v0.2.0: go.mod does not require")
}

func TestRunSpecificMessages(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	wantErr(t, run(dir, false, 1, &bytes.Buffer{}), "no engine vX.Y.Z tag")
	mustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "x")
	mustGit(t, dir, "tag", "v0.52.0")
	wantErr(t, run(dir, false, 1, &bytes.Buffer{}), "no such file")
}

func TestEngineRequirementBlocks(t *testing.T) {
	gomod := "module x\n\nrequire (\n\t" + enginePath + " v0.32.0\n)\n\nexclude (\n\t" + enginePath + " v0.52.0\n)\n\nreplace (\n\t" + enginePath + " v0.52.1\n)\n"
	v, err := engineRequirement(gomod)
	if err != nil || v.String() != "v0.32.0" {
		t.Errorf("exclude/replace block read as the requirement: %v, %v", v, err)
	}
	if _, err := engineRequirement("module x\n\nexclude (\n\t" + enginePath + " v0.52.0\n)\n"); err == nil {
		t.Error("an exclude block counted as a requirement")
	}
	if _, err := engineRequirement("module x\nexclude " + enginePath + " v0.52.0\n"); err == nil {
		t.Error("a single-line exclude counted as a requirement")
	}
}

func TestParseSemverDigitsOnly(t *testing.T) {
	for _, s := range []string{"v+1.0.0", "v1.-0.0", "v1.0.0 ", "v1.0.99999999999999999999"} {
		if _, ok := parseSemver(s); ok {
			t.Errorf("%q accepted", s)
		}
	}
}

// TestMainFlags drives main against the incident replay: the flags must reach run.
func TestMainFlags(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeWctr(t, dir, "v0.32.0")
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "commit", "-q", "-m", "wctr")
	mustGit(t, dir, "tag", "cmd/wctr/v0.4.0")
	mustGit(t, dir, "tag", "v0.34.0")
	writeWctr(t, dir, "v0.34.0")
	mustGit(t, dir, "commit", "-q", "-a", "-m", "bump")
	mustGit(t, dir, "tag", "v0.35.0")

	code := -1
	osExit = func(c int) { code = c }
	defer func() { osExit = os.Exit }()
	old := os.Args
	defer func() { os.Args = old }()
	try := func(args ...string) int {
		code = 0
		os.Args = append([]string{"wctrlag"}, args...)
		main()
		return code
	}
	if c := try("-repo", dir); c != 0 {
		t.Errorf("source one minor behind: exit %d", c)
	}
	if c := try("-repo", dir, "-release"); c != 1 {
		t.Errorf("-release did not reach the release check: exit %d", c)
	}
	if c := try("-repo", dir, "-release", "-max", "3"); c != 0 {
		t.Errorf("-max 3 did not reach the lag check: exit %d", c)
	}
	if c := try("-repo", dir, "-max", "0"); c != 1 {
		t.Errorf("-max 0 did not reach the lag check: exit %d", c)
	}
}
