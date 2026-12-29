// Package workflows checks the GitHub Actions workflows of the repository.
package workflows

// The gates of .github/workflows/release.yml (T1.8.5, review of 4f8b242):
// a manual run only builds, even on a tag ref, so every job that signs,
// releases or publishes runs only for a tag push; only the signing job gets
// an OIDC token, and it builds nothing; the workflow never runs on a branch
// push or a pull request. The Marketplace publish lives in marketplace.yml
// (T1.8.10), a reusable workflow that release.yml calls after the GitHub
// release: its OIDC identity (job_workflow_ref) is marketplace.yml, not the
// one the release is signed with. The file is read line by line, not with a YAML parser (no
// dependency for one test): jobs are the keys indented by two spaces under
// "jobs:", and a job's own keys are indented by four.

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
		for _, marker := range []string{"id-token: write", "contents: write", "secrets.", "cosign sign-blob", "gh release", "vsce publish", "ovsx publish", "environment: release", marketplaceCall} {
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
	// The Marketplace publish moved to marketplace.yml with Trusted
	// Publishing (T1.8.10): no Marketplace token is left here.
	for _, j := range jobs {
		for _, gone := range []string{"vsce publish", "VSCE_PAT"} {
			if j.contains(gone) {
				t.Errorf("job %s in release.yml still has %q: the Marketplace publish belongs in marketplace.yml", j.name, gone)
			}
		}
	}
	for _, step := range []string{"cosign sign-blob", "gh release", "ovsx publish"} {
		found := false
		for _, j := range jobs {
			found = found || (sensitive[j.name] && j.contains(step))
		}
		if !found {
			t.Errorf("no job runs %q", step)
		}
	}

	// The Marketplace publish runs on its own after the GitHub release.
	called := false
	for _, j := range jobs {
		if !j.contains(marketplaceCall) {
			continue
		}
		called = true
		if !j.contains("    needs: github-release") {
			t.Errorf("job %s calls marketplace.yml before the GitHub release exists", j.name)
		}
	}
	if !called {
		t.Errorf("no job of release.yml calls %q", marketplaceCall)
	}

	// Only the signing job asks for an OIDC token, and it builds nothing, so
	// no dependency's install script can get a signing certificate. The one
	// other job with id-token: write only calls marketplace.yml and has no
	// steps: the token it passes on names marketplace.yml.
	for _, j := range jobs {
		if !j.contains("id-token: write") {
			continue
		}
		if j.contains(marketplaceCall) {
			if j.contains("    steps:") {
				t.Errorf("job %s calls marketplace.yml and also has steps", j.name)
			}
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

// index returns the first line of the job that holds s, or -1.
func (j job) index(s string) int {
	for i, l := range j.lines {
		if strings.Contains(l, s) {
			return i
		}
	}
	return -1
}

const (
	marketplaceCall = "    uses: ./.github/workflows/marketplace.yml"
	thisRepo        = "github.repository == 'henryng15/rewindspace'"
)

// The gates of .github/workflows/marketplace.yml (T1.8.10): only called by
// release.yml (workflow_call), so it runs for a v* tag push only. The
// repository is public, so any repository can call it: its job runs only in
// this one (the caller's repository is github.repository), and it runs in
// the environment marketplace, the one the Marketplace policy names, which no
// earlier pushed version of this file used (81b4259 called it without the
// repository check and in the environment release); Trusted Publishing, so no secret; the VSIX is checked
// against the signature release.yml made before any npm code runs; nothing
// is built.
func TestMarketplaceWorkflowGates(t *testing.T) {
	head, jobs := readJobs(t, filepath.Join("..", "..", ".github", "workflows", "marketplace.yml"))
	if len(jobs) == 0 {
		t.Fatal("no job found in marketplace.yml")
	}

	var on []string
	for _, l := range head {
		if !strings.HasPrefix(strings.TrimSpace(l), "#") {
			on = append(on, l)
		}
	}
	trig := strings.Join(on, "\n")
	for _, bad := range []string{"push", "pull_request", "schedule", "workflow_run", "workflow_dispatch", "release:"} {
		if strings.Contains(trig, bad) {
			t.Errorf("marketplace.yml triggers on %q", bad)
		}
	}
	if !strings.Contains(trig, "workflow_call:") {
		t.Errorf("marketplace.yml should trigger on workflow_call: only\n%s", trig)
	}

	published := false
	for _, j := range jobs {
		if cond := j.jobIf(); !strings.Contains(cond, tagPush) || !strings.Contains(cond, thisRepo) {
			t.Errorf("job %s: its if: is %q, want it to hold %q and %q", j.name, cond, thisRepo, tagPush)
		}
		if !j.contains("    environment: marketplace") {
			t.Errorf("job %s does not run in the environment marketplace", j.name)
		}
		for _, bad := range []string{"secrets.", "VSCE_PAT", "cosign sign-blob", "go build", "go run", "npm run", "npm install"} {
			if j.contains(bad) {
				t.Errorf("job %s has %q", j.name, bad)
			}
		}
		if !j.contains("vsce publish") {
			continue
		}
		published = true
		if !j.contains("vsce publish --oidc") {
			t.Errorf("job %s publishes without --oidc", j.name)
		}
		if !j.contains("id-token: write") {
			t.Errorf("job %s publishes with --oidc but has no id-token: write", j.name)
		}
		verify, install, publish := j.index("cosign verify-blob"), j.index("npm ci --ignore-scripts"), j.index("vsce publish --oidc")
		if verify < 0 || install < 0 || !(verify < install && install < publish) {
			t.Errorf("job %s: want cosign verify-blob (line %d), then npm ci --ignore-scripts (line %d), then vsce publish --oidc (line %d)", j.name, verify, install, publish)
		}
		// The file checked is the file published.
		const vsix = "rewindspace-linux-x64.vsix"
		if l := j.index("cosign verify-blob"); l < 0 || !strings.Contains(strings.Join(j.lines[l:l+3], "\n"), "--bundle "+vsix+".sigstore.json") || !strings.Contains(strings.Join(j.lines[l:l+3], "\n"), "token.actions.githubusercontent.com "+vsix) {
			t.Errorf("job %s does not check the signature of %s", j.name, vsix)
		}
		if !j.contains("--packagePath ../release/" + vsix) {
			t.Errorf("job %s does not publish ../release/%s, the file it checked", j.name, vsix)
		}
		if !j.contains("/.github/workflows/release.yml@") {
			t.Errorf("job %s does not check the signature against the identity of release.yml", j.name)
		}
	}
	if !published {
		t.Error("no job in marketplace.yml runs vsce publish")
	}
}
