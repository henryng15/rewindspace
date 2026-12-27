package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCorpora(t *testing.T) {
	const in = `# Benchmark corpora
[[corpus]]
id = "C-ONE"   # a trailing comment
description = "a \"quoted\" word # not a comment"
git_url = "https://example.com/r.git"
git_commit = "0123456789abcdef0123456789abcdef01234567"
git_path = "packages/x"
generate_files = 3
files = 10
bytes = 2048

[[corpus]]
id = "C-TWO"
generator = "churn"
`
	got, err := parseCorpora(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []Corpus{
		{ID: "C-ONE", Description: `a "quoted" word # not a comment`, GitURL: "https://example.com/r.git",
			GitCommit: "0123456789abcdef0123456789abcdef01234567", GitPath: "packages/x", GenerateFiles: 3, Files: 10, Bytes: 2048},
		{ID: "C-TWO", Generator: "churn"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d corpora, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("corpus %d:\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
	c, err := findCorpus(got, "C-TWO")
	if err != nil || c.Generator != "churn" {
		t.Errorf("findCorpus C-TWO = %+v, %v", c, err)
	}
	if _, err := findCorpus(got, "C-NONE"); err == nil {
		t.Error("findCorpus C-NONE: no error")
	}
}

func TestParseCorporaErrors(t *testing.T) {
	const commit = `git_commit = "0123456789abcdef0123456789abcdef01234567"` + "\n"
	const git = `git_url = "u"` + "\n" + commit + "files = 1\nbytes = 1\n"
	for name, in := range map[string]string{
		"key before a table":  `id = "C"`,
		"unknown table":       "[corpus]\n",
		"unknown key":         "[[corpus]]\nid = \"C\"\ncolour = \"red\"\n",
		"no id":               "[[corpus]]\ngenerator = \"g\"\n",
		"duplicate id":        "[[corpus]]\nid = \"C\"\ngenerator = \"g\"\n[[corpus]]\nid = \"C\"\ngenerator = \"g\"\n",
		"duplicate key":       "[[corpus]]\nid = \"C\"\nid = \"D\"\ngenerator = \"g\"\n",
		"no equals":           "[[corpus]]\nid \"C\"\n",
		"unterminated string": "[[corpus]]\nid = \"C\n",
		"string for integer":  "[[corpus]]\nid = \"C\"\ngenerator = \"g\"\nfiles = \"1\"\n",
		"integer for string":  "[[corpus]]\nid = 1\n",
		"negative count":      "[[corpus]]\nid = \"C\"\n" + git + "generate_files = -1\n",
		"no source":           "[[corpus]]\nid = \"C\"\nfiles = 1\n",
		"both sources":        "[[corpus]]\nid = \"C\"\ngenerator = \"g\"\n" + git,
		"short commit":        "[[corpus]]\nid = \"C\"\ngit_url = \"u\"\ngit_commit = \"abc\"\nfiles = 1\nbytes = 1\n",
		"git without counts":  "[[corpus]]\nid = \"C\"\ngit_url = \"u\"\n" + commit,
		"path escapes":        "[[corpus]]\nid = \"C\"\n" + git + "git_path = \"../x\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := parseCorpora(strings.NewReader(in)); err == nil {
				t.Errorf("no error, got %+v", got)
			}
		})
	}
}

// The repository's own bench/corpora.toml lists the five corpora of
// engineering standards section 3.2, the git ones pinned and counted.
func TestRepoCorpora(t *testing.T) {
	f, err := os.Open(filepath.Join("..", "corpora.toml"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	list, err := parseCorpora(f)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range list {
		ids = append(ids, c.ID)
	}
	if got, want := strings.Join(ids, " "), "C-SMALL C-MEDIUM C-LARGE C-BINARY C-CHURN"; got != want {
		t.Errorf("corpora %s, want %s", got, want)
	}
	for _, id := range []string{"C-SMALL", "C-MEDIUM", "C-LARGE"} {
		c, err := findCorpus(list, id)
		if err != nil {
			t.Fatal(err)
		}
		if c.GitURL == "" || c.Files == 0 || c.Bytes == 0 {
			t.Errorf("%s is not a pinned and counted git corpus: %+v", id, c)
		}
	}
}
