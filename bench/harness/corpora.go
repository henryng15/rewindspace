package main

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Corpus is one entry of bench/corpora.toml (engineering standards
// section 3.2). A git corpus is a tree at a pinned commit, optionally one
// folder of it, plus GenerateFiles generated text files; a generator
// corpus is made by the benchmark that uses it.
type Corpus struct {
	ID          string
	Description string
	// GitURL, GitCommit (40 hex digits) and GitPath (a folder of the
	// tree, empty for all of it) name the source of a git corpus.
	GitURL, GitCommit, GitPath string
	// GenerateFiles text files are added under generated/ after the
	// checkout (generate in fetch.go).
	GenerateFiles int
	// Generator names the program of a generator corpus.
	Generator string
	// Files and Bytes are the exact counts of a fetched git corpus:
	// regular files and symlinks, a symlink counting the length of its
	// target. Fetch fails when they differ.
	Files, Bytes int64
}

var (
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// idPattern keeps an id a plain name: it builds paths under the cache
	// that fetch removes.
	idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// parseCorpora reads the subset of TOML bench/corpora.toml uses: comments,
// [[corpus]] tables and key = value lines whose value is a basic string or
// a decimal integer.
func parseCorpora(r io.Reader) ([]Corpus, error) {
	var list []Corpus
	var seen map[string]bool // keys of the current table
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		fail := func(format string, a ...any) error {
			return fmt.Errorf("corpora line %d: %s", n, fmt.Sprintf(format, a...))
		}
		if strings.HasPrefix(line, "[") {
			if stripComment(line) != "[[corpus]]" {
				return nil, fail("unknown table %s", line)
			}
			list = append(list, Corpus{})
			seen = map[string]bool{}
			continue
		}
		if len(list) == 0 {
			return nil, fail("key outside a [[corpus]] table")
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fail("want key = value")
		}
		key = strings.TrimSpace(key)
		if seen[key] {
			return nil, fail("key %s set twice", key)
		}
		seen[key] = true
		val, isString, err := parseValue(strings.TrimSpace(raw))
		if err != nil {
			return nil, fail("%s: %v", key, err)
		}
		c := &list[len(list)-1]
		str := map[string]*string{"id": &c.ID, "description": &c.Description, "git_url": &c.GitURL,
			"git_commit": &c.GitCommit, "git_path": &c.GitPath, "generator": &c.Generator}
		num := map[string]*int64{"files": &c.Files, "bytes": &c.Bytes}
		if p, ok := str[key]; ok {
			if !isString {
				return nil, fail("%s wants a string", key)
			}
			*p = val
			continue
		}
		if key != "generate_files" && num[key] == nil {
			return nil, fail("unknown key %s", key)
		}
		if isString {
			return nil, fail("%s wants an integer", key)
		}
		v, err := strconv.ParseInt(val, 10, 64)
		if err != nil || v < 0 {
			return nil, fail("%s wants a count, got %s", key, val)
		}
		if key == "generate_files" {
			c.GenerateFiles = int(v)
		} else {
			*num[key] = v
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, c := range list {
		if err := c.check(); err != nil {
			return nil, err
		}
		if ids[c.ID] {
			return nil, fmt.Errorf("corpus %s listed twice", c.ID)
		}
		ids[c.ID] = true
	}
	return list, nil
}

// check reports a corpus that is neither a pinned and counted git corpus
// nor a generator corpus.
func (c Corpus) check() error {
	switch {
	case c.ID == "":
		return fmt.Errorf("a corpus has no id")
	case !idPattern.MatchString(c.ID):
		return fmt.Errorf("corpus id %q: use letters, digits, '.', '_' and '-', starting with a letter or digit", c.ID)
	case c.Generator != "" && (c.GitURL != "" || c.GitCommit != "" || c.GitPath != "" || c.GenerateFiles > 0):
		return fmt.Errorf("corpus %s has both a generator and a git source", c.ID)
	case c.Generator != "":
		return nil
	case c.GitURL == "":
		return fmt.Errorf("corpus %s has neither git_url nor generator", c.ID)
	case !commitPattern.MatchString(c.GitCommit):
		return fmt.Errorf("corpus %s: git_commit %q is not 40 lowercase hex digits", c.ID, c.GitCommit)
	case c.Files == 0 || c.Bytes == 0:
		return fmt.Errorf("corpus %s: a git corpus needs files and bytes", c.ID)
	case c.GitPath != "" && (path.IsAbs(c.GitPath) || path.Clean(c.GitPath) != c.GitPath || c.GitPath == ".." || strings.HasPrefix(c.GitPath, "../")):
		return fmt.Errorf("corpus %s: git_path %q is not a clean folder of the tree", c.ID, c.GitPath)
	}
	return nil
}

// parseValue reads a basic string or an integer, with an optional
// comment after it.
func parseValue(s string) (val string, isString bool, err error) {
	if !strings.HasPrefix(s, `"`) {
		return stripComment(s), false, nil
	}
	end := 1
	for ; end < len(s) && s[end] != '"'; end++ {
		if s[end] == '\\' {
			end++
		}
	}
	if end >= len(s) {
		return "", true, fmt.Errorf("unterminated string")
	}
	val, err = strconv.Unquote(s[:end+1])
	if err != nil {
		return "", true, err
	}
	if rest := stripComment(s[end+1:]); rest != "" {
		return "", true, fmt.Errorf("text after the string: %s", rest)
	}
	return val, true, nil
}

// stripComment drops a # comment from text that holds no string.
func stripComment(s string) string {
	s, _, _ = strings.Cut(s, "#")
	return strings.TrimSpace(s)
}

// findCorpus returns the corpus id of list.
func findCorpus(list []Corpus, id string) (Corpus, error) {
	for _, c := range list {
		if c.ID == id {
			return c, nil
		}
	}
	return Corpus{}, fmt.Errorf("no corpus %s in bench/corpora.toml", id)
}
