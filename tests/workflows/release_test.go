// Package workflows checks the GitHub Actions workflows of the repository.
package workflows

// The gates of .github/workflows/release.yml (T1.8.5, review of 4f8b242):
// a manual run only builds, even on a tag ref, so every job that signs,
// releases or publishes runs only for a tag push; only the signing job gets
// an OIDC token, and it builds nothing; the workflow never runs on a branch
// push or a pull request. The file is read line by line, not with a YAML
// parser (no dependency for one test): jobs are the keys indented by two
// spaces under "jobs:", and a job's own keys are indented by four.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type job struct {
	name  string
	lines []string
}

// readJobs returns the top-level keys before "jobs:" and the jobs.
func readJobs(t *testing.T, path string) (head []string, jobs []job) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	jobKey := regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*$`)
	inJobs := false
	for _, l := range strings.Split(string(b), "\n") {
		switch {
		case l == "jobs:":
			inJobs = true
		case !inJobs:
			head = append(head, l)
		case jobKey.MatchString(l):
			jobs = append(jobs, job{name: jobKey.FindStringSubmatch(l)[1]})
		case len(jobs) > 0:
			jobs[len(jobs)-1].lines = append(jobs[len(jobs)-1].lines, l)
		}
	}
	return head, jobs
}

func (j job) contains(s string) bool {
	for _, l := range j.lines {
		if strings.Contains(l, s) {
			return true
		}
	}
	return false
}

// jobIf returns the job's own if: condition, or "" when it has none.
func (j job) jobIf() string {
	for _, l := range j.lines {
		if v, ok := strings.CutPrefix(l, "    if:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

const tagPush = "github.event_name == 'push' && startsWith(github.ref, 'refs/tags/v')"

func TestReleaseWorkflowGates(t *testing.T) {
	head, jobs := readJobs(t, filepath.Join("..", "..", ".github", "workflows", "release.yml"))
	if len(jobs) == 0 {
		t.Fatal("no job found in release.yml")
	}

	// Triggers: a tag push and a manual run, nothing else.
	on := strings.Join(head, "\n")
	for _, bad := range []string{"pull_request", "branches", "schedule", "workflow_run"} {
		if strings.Contains(on, bad) {
			t.Errorf("release.yml triggers on %q", bad)
		}
	}
	if !strings.Contains(on, `- "v*"`) || !strings.Contains(on, "workflow_dispatch:") {
		t.Errorf("release.yml should trigger on tags v* and workflow_dispatch:\n%s", on)
	}

	// Each job that signs, releases or publishes runs only for a tag push.
	sensitive := map[string]bool{}
	for _, j := range jobs {
		for _, marker := range []string{"id-token: write", "contents: write", "secrets.", "cosign sign-blob", "gh release", "vsce publish", "ovsx publish", "environment: release"} {
			if j.contains(marker) {
				sensitive[j.name] = true
			}
		}
		if !sensitive[j.name] {
			continue
		}
		if cond := j.jobIf(); !strings.Contains(cond, tagPush) {
			t.Errorf("job %s signs, releases or publishes, but its if: is %q, want it to hold %q", j.name, cond, tagPush)
		}
	}
	for _, step := range []string{"cosign sign-blob", "gh release", "vsce publish", "ovsx publish"} {
		found := false
		for _, j := range jobs {
			found = found || (sensitive[j.name] && j.contains(step))
		}
		if !found {
			t.Errorf("no job runs %q", step)
		}
	}

	// Only the signing job asks for an OIDC token, and it builds nothing, so
	// no dependency's install script can get a signing certificate.
	for _, j := range jobs {
		if !j.contains("id-token: write") {
			continue
		}
		if !j.contains("cosign sign-blob") {
			t.Errorf("job %s has id-token: write but does not sign", j.name)
		}
		for _, build := range []string{"npm ", "npx ", "go build", "go run"} {
			if j.contains(build) {
				t.Errorf("job %s has id-token: write and runs %q", j.name, build)
			}
		}
	}
}
