package store

import (
	"strings"
	"testing"
)

// Every fixture is fake, and is joined from parts so that no scanner reads
// this file as holding a token.
var (
	fakeBody   = strings.Repeat("FAKE0", 8)
	fakeGitHub = "ghp_" + fakeBody
	fakeSK     = "sk-" + fakeBody
	fakeAWS    = "AKIA" + "FAKEFAKEFAKE0000"
	fakeSlack  = "xox" + "b-0000-0000-" + fakeBody
	fakeBase64 = "ZmFrZS+ZmFrZS/ZmFrZS" + "ZmFrZQ=="
)

func TestMaskCommand(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"empty", "", ""},
		{"plain command", "git commit -m 'fix the parser'", "git commit -m 'fix the parser'"},
		{"github classic", "gh auth login --with-token " + fakeGitHub, "gh auth login --with-token ghp_…"},
		{"github oauth", "echo gho_" + fakeBody, "echo gho_…"},
		{"github user", "echo ghu_" + fakeBody, "echo ghu_…"},
		{"github server", "echo ghs_" + fakeBody, "echo ghs_…"},
		{"github refresh", "echo ghr_" + fakeBody, "echo ghr_…"},
		{"github fine grained", "echo github_pat_" + fakeBody + "_" + fakeBody, "echo github_pat_…"},
		{"token in url", "git clone https://" + fakeGitHub + "@github.com/o/r.git", "git clone https://ghp_…@github.com/o/r.git"},
		{"after url escape", "curl 'https://x.test/?a=token%20" + fakeGitHub + "'", "curl 'https://x.test/?a=token%20ghp_…'"},
		{"sk", "llm --key " + fakeSK, "llm --key sk-…"},
		{"sk project", "llm --key sk-proj-" + fakeBody, "llm --key sk-…"},
		{"sk glued to flag", "llm -k" + fakeSK, "llm -ksk-…"},
		{"short sk word", "ls task-list disk-usage", "ls task-list disk-usage"},
		{"aws", "aws configure set aws_access_key_id " + fakeAWS, "aws configure set aws_access_key_id AKIA…"},
		{"aws temporary", "echo ASIA" + "FAKEFAKEFAKE0000", "echo ASIA…"},
		{"slack", "curl -d token=" + fakeSlack, "curl -d token=xox…"},
		{"two tokens", "x " + fakeGitHub + " " + fakeAWS, "x ghp_… AKIA…"},
		{"base64 env", "API_SECRET=" + fakeBase64 + " ./run.sh", "API_SECRET=… ./run.sh"},
		{"base64 flag double quoted", `deploy --token="` + fakeBase64 + `"`, `deploy --token="…"`},
		{"base64 single quoted", "export K='" + fakeBase64 + "'; make", "export K='…'; make"},
		{"base64url", "K=" + strings.Repeat("fa-_", 6), "K=…"},
		{"dotted token", "JWT=" + fakeBody + ".ZmFrZQ.c2ln next", "JWT=… next"},
		{"known token after equals", "GH_TOKEN=" + fakeGitHub + " gh pr list", "GH_TOKEN=ghp_… gh pr list"},
		{"prefix inside base64 value", "K=" + fakeBody + "AKIA" + fakeBody, "K=…"},
		{"short value", "make -j4 MODE=release CGO_ENABLED=1", "make -j4 MODE=release CGO_ENABLED=1"},
		{"19 characters", "K=" + strings.Repeat("a", 19), "K=" + strings.Repeat("a", 19)},
		{"20 characters", "K=" + strings.Repeat("a", 20), "K=…"},
		{"long without equals", "git show " + strings.Repeat("a1", 20), "git show " + strings.Repeat("a1", 20)},
		{"multiline", "K=" + fakeBase64 + "\necho " + fakeGitHub, "K=…\necho ghp_…"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MaskCommand(tt.in)
			if got != tt.want {
				t.Errorf("MaskCommand(%q) = %q, want %q", tt.in, got, tt.want)
			}
			if again := MaskCommand(got); again != got {
				t.Errorf("masking twice gives %q, want %q", again, got)
			}
		})
	}
}
