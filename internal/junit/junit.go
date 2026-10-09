// Package junit parses JUnit XML into the one question a failed run has to answer: which tests
// failed. It reads the files on the host, because the worktree is mounted and whatever the guest
// wrote under it is already a host file.
package junit

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BarakChamo/boxer/internal/config"
)

// Summary is the parsed result of one or more report files.
type Summary struct {
	Tests    int
	Failures int
	Errors   int
	Skipped  int
	// Failed names every failing and erroring case, "suite/case", sorted.
	Failed []string
	// Files are the reports that were actually read.
	Files []string
	// Outside are the patterns that reach outside root, which were not followed there. A pattern
	// is named rather than what it matched: the match is a host path the guest should not learn of.
	Outside []string
	// TooLarge are reports over MaxReportBytes, which were skipped. One such file used to abort
	// the whole collection, and the reports beside it went unread.
	TooLarge []string
	// NotRegular are matches that are not regular files (a FIFO, a socket), which were skipped
	// unread. Skipping one silently left a run with no summary and no word why.
	NotRegular []string
}

// Passed is the count that is neither failed, errored, nor skipped.
func (s Summary) Passed() int { return s.Tests - s.Failures - s.Errors - s.Skipped }

// Bad reports whether anything failed or errored. A skip is not a failure.
func (s Summary) Bad() bool { return s.Failures+s.Errors > 0 }

// Line is the one-line form for a terminal.
func (s Summary) Line() string {
	return fmt.Sprintf("tests %d passed, %d failed, %d error, %d skipped (%d file(s))",
		s.Passed(), s.Failures, s.Errors, s.Skipped, len(s.Files))
}

// suite decodes both roots. <testsuites> nests <testsuite>; a bare <testsuite> decodes into the
// same struct with no children, because encoding/xml ignores the root element's name unless the
// type declares an XMLName.
type suite struct {
	Name   string  `xml:"name,attr"`
	Suites []suite `xml:"testsuite"`
	Cases  []struct {
		Name      string `xml:"name,attr"`
		Classname string `xml:"classname,attr"`
		Failure   *struct {
			Message string `xml:"message,attr"`
		} `xml:"failure"`
		Error *struct {
			Message string `xml:"message,attr"`
		} `xml:"error"`
		Skipped *struct{} `xml:"skipped"`
	} `xml:"testcase"`
}

// Parse reads one report. Counts come from the cases and never from the tests=/failures=
// attributes: frameworks disagree about what those mean, and they are the part that lies.
func Parse(b []byte) (Summary, error) {
	var root suite
	if err := xml.Unmarshal(b, &root); err != nil {
		return Summary{}, err
	}
	var s Summary
	walk(root, "", &s)
	sort.Strings(s.Failed)
	return s, nil
}

func walk(su suite, parent string, s *Summary) {
	name := su.Name
	if parent != "" && name != "" {
		name = parent + "/" + name
	} else if name == "" {
		name = parent
	}
	for _, c := range su.Cases {
		s.Tests++
		id := c.Name
		if c.Classname != "" {
			id = c.Classname + "." + c.Name
		}
		if name != "" {
			id = name + "/" + id
		}
		switch {
		case c.Failure != nil:
			s.Failures++
			s.Failed = append(s.Failed, id)
		case c.Error != nil:
			s.Errors++
			s.Failed = append(s.Failed, id)
		case c.Skipped != nil:
			s.Skipped++
		}
	}
	for _, child := range su.Suites {
		walk(child, name, s)
	}
}

// MaxReportBytes caps one report. A large suite writes megabytes; this is for a guest that wrote
// gigabytes to stall the host.
const MaxReportBytes = 64 << 20

// Collect parses every report matching the patterns, resolved against root. Only files modified
// at or after since are read: a stale green report from yesterday reporting success is the one
// failure mode that would make this actively harmful.
//
// A pattern that matches nothing is not an error — a run that failed before it wrote its report
// is exactly when this is called.
//
// Only files inside root are read. The patterns come from boxer.toml, which code in the sandbox
// can write: an absolute pattern or one with a `..` is refused before it is globbed, because the
// glob alone walked the host's filesystem and every match was echoed back. A match that resolves
// outside through a planted symlink is not read, and its pattern is listed in Outside, however old
// its target is. A FIFO or any other file that is not regular is skipped without blocking and
// listed in NotRegular.
//
// ponytail: a relative pattern still globs through a symlinked directory the guest planted, which
// costs time but reads and reports nothing; walk the tree by hand if that time ever matters.
func Collect(root string, patterns []string, since time.Time) (Summary, error) {
	var out Summary
	seen := map[string]bool{}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return out, nil // no worktree, no reports
	}
	outside := func(pat string) {
		if !slices.Contains(out.Outside, pat) {
			out.Outside = append(out.Outside, pat)
		}
	}
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if !filepath.IsLocal(pat) {
			outside(pat)
			continue
		}
		matches, err := filepath.Glob(filepath.Join(root, pat))
		if err != nil {
			return out, fmt.Errorf("junit pattern %q: %w", pat, err)
		}
		for _, m := range matches {
			if seen[m] {
				continue
			}
			// Before the age check: a link to an old host file was skipped as stale, without the
			// warning a link to a new one got.
			if real, err := filepath.EvalSymlinks(m); err == nil && !within(realRoot, real) {
				outside(pat)
				continue
			}
			st, err := os.Stat(m)
			if err != nil || st.IsDir() {
				continue
			}
			if !st.Mode().IsRegular() {
				seen[m] = true
				out.NotRegular = append(out.NotRegular, m)
				continue
			}
			if st.ModTime().Before(since) {
				continue
			}
			b, err := config.ReadGuestFile(m, realRoot, MaxReportBytes)
			if errors.Is(err, config.ErrOutside) {
				outside(pat)
				continue
			}
			if errors.Is(err, config.ErrNotRegular) {
				seen[m] = true
				out.NotRegular = append(out.NotRegular, m)
				continue
			}
			if errors.Is(err, config.ErrTooLarge) {
				seen[m] = true
				out.TooLarge = append(out.TooLarge, m)
				continue
			}
			if err != nil {
				continue
			}
			s, err := Parse(b)
			if err != nil {
				return out, fmt.Errorf("%s: %w", m, err)
			}
			seen[m] = true
			out.Tests += s.Tests
			out.Failures += s.Failures
			out.Errors += s.Errors
			out.Skipped += s.Skipped
			out.Failed = append(out.Failed, s.Failed...)
			out.Files = append(out.Files, m)
		}
	}
	sort.Strings(out.Failed)
	sort.Strings(out.Files)
	return out, nil
}

// within reports whether p, a resolved path, is root or below it.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
