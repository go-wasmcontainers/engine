// Command wctrlag fails when the nested module cmd/wctr lags the engine.
//
// cmd/wctr is a nested module (tags cmd/wctr/vX.Y.Z) that
// `go install github.com/go-wasmcontainers/engine/cmd/wctr@latest` builds.
// Bumping its go.mod on main does not release it: between v0.4.0 (engine
// v0.32.0) and v0.5.0 the engine went from v0.32.0 to v0.52.0 and users kept
// installing the old CLI. Two checks, both "more than one minor behind":
//
//	source   cmd/wctr/go.mod, as checked out, requires an engine that is
//	         not more than -max minors behind the highest engine tag;
//	release  cmd/wctr/go.mod AT the highest cmd/wctr tag requires one
//	         (what users actually get). Needs -release.
//
// Usage: go -C tools/wctrlag run . -repo ../.. [-release] [-max 1]
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const (
	enginePath = "github.com/go-wasmcontainers/engine"
	wctrDir    = "cmd/wctr"
)

// semver is a vMAJOR.MINOR.PATCH release version (no pre-release).
type semver struct{ major, minor, patch int }

func (v semver) String() string { return fmt.Sprintf("v%d.%d.%d", v.major, v.minor, v.patch) }

func (v semver) less(o semver) bool {
	if v.major != o.major {
		return v.major < o.major
	}
	if v.minor != o.minor {
		return v.minor < o.minor
	}
	return v.patch < o.patch
}

// parseSemver accepts exactly vX.Y.Z with decimal parts.
func parseSemver(s string) (semver, bool) {
	rest, ok := strings.CutPrefix(s, "v")
	if !ok {
		return semver{}, false
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	var n [3]int
	for i, p := range parts {
		if p == "" || (len(p) > 1 && p[0] == '0') {
			return semver{}, false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return semver{}, false
			}
		}
		x, err := strconv.Atoi(p)
		if err != nil {
			return semver{}, false
		}
		n[i] = x
	}
	return semver{n[0], n[1], n[2]}, true
}

// highest returns the highest vX.Y.Z among the tags that are prefix (empty or
// ending in "/") followed by a release version and nothing else.
func highest(tags []string, prefix string) (semver, bool) {
	var best semver
	found := false
	for _, t := range tags {
		rest, ok := strings.CutPrefix(t, prefix)
		if !ok || strings.Contains(rest, "/") {
			continue
		}
		v, ok := parseSemver(rest)
		if !ok {
			continue
		}
		if !found || best.less(v) {
			best, found = v, true
		}
	}
	return best, found
}

// engineRequirement reads the version cmd/wctr/go.mod requires of the engine.
func engineRequirement(gomod string) (semver, error) {
	var got semver
	found := false
	block := ""
	for _, line := range strings.Split(gomod, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		switch {
		case len(f) == 2 && f[1] == "(":
			block = f[0]
			continue
		case len(f) == 1 && f[0] == ")":
			block = ""
			continue
		case block == "" && len(f) > 1 && f[0] == "require":
			f = f[1:]
		case block != "require":
			continue // exclude, replace, retract, tool blocks and other directives
		}
		if len(f) == 2 && f[0] == enginePath {
			v, ok := parseSemver(f[1])
			if !ok {
				return semver{}, fmt.Errorf("go.mod requires %s %q, which is not a release version", enginePath, f[1])
			}
			got, found = v, true
		}
	}
	if !found {
		return semver{}, fmt.Errorf("go.mod does not require %s", enginePath)
	}
	return got, nil
}

// lagMinors is how many minors have behind lags latest; a lower major is
// reported as a huge lag, a higher have as none.
func lagMinors(have, latest semver) int {
	if have.major < latest.major {
		return 1 << 30
	}
	if have.major > latest.major || have.minor >= latest.minor {
		return 0
	}
	return latest.minor - have.minor
}

func checkLag(what string, have, latest semver, max int) error {
	if lag := lagMinors(have, latest); lag > max {
		return fmt.Errorf("%s requires engine %s, %d minors behind the latest engine tag %s (allowed: %d)", what, have, lag, latest, max)
	}
	return nil
}

func git(repo string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func run(repo string, release bool, max int, stdout io.Writer) error {
	out, err := git(repo, "tag", "--list")
	if err != nil {
		return err
	}
	tags := strings.Fields(out)
	latest, ok := highest(tags, "")
	if !ok {
		return errors.New("no engine vX.Y.Z tag: fetch the tags (actions/checkout fetch-depth: 0)")
	}
	data, err := os.ReadFile(repo + "/" + wctrDir + "/go.mod")
	if err != nil {
		return err
	}
	src, err := engineRequirement(string(data))
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "latest engine tag %s; cmd/wctr/go.mod requires %s\n", latest, src)
	var failures []error
	if err := checkLag("cmd/wctr/go.mod (source)", src, latest, max); err != nil {
		failures = append(failures, err)
	}
	if release {
		last, ok := highest(tags, wctrDir+"/")
		if !ok {
			return errors.New("no cmd/wctr/vX.Y.Z tag")
		}
		tag := wctrDir + "/" + last.String()
		old, err := git(repo, "show", tag+":"+wctrDir+"/go.mod")
		if err != nil {
			return err
		}
		rel, err := engineRequirement(old)
		if err != nil {
			return fmt.Errorf("%s: %w", tag, err)
		}
		fmt.Fprintf(stdout, "latest wctr tag %s requires %s\n", tag, rel)
		if err := checkLag("released "+tag, rel, latest, max); err != nil {
			failures = append(failures, fmt.Errorf("%w; tag cmd/wctr with ghrelease", err))
		}
	}
	return errors.Join(failures...)
}

var osExit = os.Exit

func main() {
	repo, release, max := ".", false, 1
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-repo":
			i++
			if i >= len(args) {
				fmt.Fprintln(os.Stderr, "wctrlag: -repo needs a value")
				osExit(2)
				return
			}
			repo = args[i]
		case "-max":
			i++
			n := -1
			if i < len(args) {
				if x, err := strconv.Atoi(args[i]); err == nil {
					n = x
				}
			}
			if n < 0 {
				fmt.Fprintln(os.Stderr, "wctrlag: -max needs a non-negative integer")
				osExit(2)
				return
			}
			max = n
		case "-release":
			release = true
		default:
			fmt.Fprintf(os.Stderr, "wctrlag: unknown argument %q\n", args[i])
			osExit(2)
			return
		}
	}
	if err := run(repo, release, max, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "wctrlag: %v\n", err)
		osExit(1)
	}
}
