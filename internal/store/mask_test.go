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
	// The dotted shape of a GitHub server token: an app id and a JWT.
	fakeAppToken = "ghs_" + "123456_" + strings.Repeat("HEAD", 6) + "." + fakeBody + "." + fakeBody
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
		{"after url escape", "curl https://x.test/token%20" + fakeGitHub, "curl https://x.test/token%20ghp_…"},
		{"github dotted", "echo " + fakeAppToken + " done", "echo ghs_… done"},
		{"github dotted in url", "git clone https://x-access-token:" + fakeAppToken + "@github.com/o/r", "git clone https://x-access-token:ghs_…@github.com/o/r"},
		{"github dotted after equals", "T=" + fakeAppToken, "T=ghs_…"},
		{"host after github token", "echo " + fakeGitHub + ".github.com", "echo ghp_….github.com"},
		{"15 after github prefix", "echo ghp_" + strings.Repeat("a", 15), "echo ghp_" + strings.Repeat("a", 15)},
		{"16 after github prefix", "echo ghp_" + strings.Repeat("a", 16), "echo ghp_…"},
		{"github letters in a word", "cat highs_and_lows.csv", "cat highs_and_lows.csv"},
		{"15 after sk", "echo sk-" + strings.Repeat("a", 15), "echo sk-" + strings.Repeat("a", 15)},
		{"16 after sk", "echo sk-" + strings.Repeat("a", 16), "echo sk-…"},
		{"sk", "llm --key " + fakeSK, "llm --key sk-…"},
		{"sk project", "llm --key sk-proj-" + fakeBody, "llm --key sk-…"},
		{"sk glued to flag", "llm -k" + fakeSK, "llm -ksk-…"},
		{"short sk word", "ls task-list disk-usage", "ls task-list disk-usage"},
		{"aws", "aws configure set aws_access_key_id " + fakeAWS, "aws configure set aws_access_key_id AKIA…"},
		{"aws temporary", "echo ASIA" + "FAKEFAKEFAKE0000", "echo ASIA…"},
		{"slack", "curl -d token=" + fakeSlack, "curl -d token=xox…"},
		{"slack percent encoded", "curl -b 'd=" + "xox" + "d-" + fakeBody + "%2B" + fakeBody + "%2f" + fakeBody + "%3D' x", "curl -b 'd=xox…' x"},
		{"slack percent encoded without equals", "echo " + "xox" + "d-" + fakeBody + "%2B" + fakeBody, "echo xox…"},
		{"percent encoded value", "curl 'https://x.test/?sig=" + fakeBody + "%2B" + fakeBody + "%2F" + fakeBody + "%3D&a=1'", "curl 'https://x.test/?sig=…&a=1'"},
		{"early percent escape", "sig=FAKE%2B" + fakeBody, "sig=…"},
		{"short dotted prefix", "VAULT_TOKEN=" + "hvs." + fakeBody + " vault read x", "VAULT_TOKEN=… vault read x"},
		{"two dotted parts first", "SENDGRID_API_KEY=" + "SG." + strings.Repeat("a", 22) + "." + fakeBody + " send", "SENDGRID_API_KEY=… send"},
		{"short dotted name", "open file=report.final.pdf", "open file=report.final.pdf"},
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
