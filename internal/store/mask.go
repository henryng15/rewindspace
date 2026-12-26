package store

import (
	"regexp"
	"strings"
)

// The patterns of phase 1 section 5.6. The first group is what stays
// visible; what follows it is the secret. None requires a word boundary, so
// that a token glued to a flag or to a URL escape is still found.
const tokenPatterns = `(gh[pousr]_|github_pat_)[A-Za-z0-9_-]{4,}` +
	`|(sk-)[A-Za-z0-9_-]{16,}` +
	`|(AKIA|ASIA)[0-9A-Z]{8,}` +
	`|(xox)[a-z]-[A-Za-z0-9-]{4,}`

var (
	tokenRE = regexp.MustCompile(tokenPatterns)
	// A long base64 or base64url string after "=", optionally quoted, with
	// any dot-joined parts that follow it (a JWT).
	assignedRE = regexp.MustCompile(`(=["']?)([A-Za-z0-9+/_-]{20,}={0,2}(?:\.[A-Za-z0-9+/_=-]+)*)`)
)

// MaskCommand returns cmd with known token patterns replaced by their prefix
// and an ellipsis, for display (phase 1 section 5.6). It is not applied to
// what is stored.
func MaskCommand(cmd string) string {
	// Assigned values go first: masking a prefix found in the middle of one
	// would leave its start visible.
	cmd = assignedRE.ReplaceAllStringFunc(cmd, func(m string) string {
		s := assignedRE.FindStringSubmatch(m)
		lead, value := s[1], s[2]
		if loc := tokenRE.FindStringIndex(value); loc != nil && loc[0] == 0 {
			return lead + maskToken(value)
		}
		return lead + "…"
	})
	return tokenRE.ReplaceAllStringFunc(cmd, maskToken)
}

// maskToken masks a string that starts with a token, keeping only the prefix.
func maskToken(token string) string {
	s := tokenRE.FindStringSubmatch(token)
	return strings.Join(s[1:], "") + "…"
}
