// Package capture turns workspace changes into stored versions. This file
// holds the exclude engine: which paths of a workspace are in scope
// (docs/01-protection-guarantees.md sections 1.3 and 1.4).
package capture

import "io/fs"

// Class says why a path is or is not captured into the general store.
type Class int

const (
	// InScope paths are captured (subject to the size limit, spec 1.1).
	InScope Class = iota
	// ExcludedDefault paths are under a default exclude of spec 1.3.
	ExcludedDefault
	// ExcludedUser paths match a rewindspace.exclude rule.
	ExcludedUser
	// ExcludedSecret paths match a secret pattern of spec 1.4 and the user
	// has not opted in to protecting secret files.
	ExcludedSecret
	// GitObjects paths are Git pack files, handled by Git protection
	// (spec 1.5) and not by the general store.
	GitObjects
)

// String returns a stable id for the class.
func (c Class) String() string {
	return ""
}

// Decision is the engine's answer for one path.
type Decision struct {
	Class Class
	// Rule is the rule that decided: a pattern of the spec 1.3 table, a
	// rewindspace.exclude entry as configured, or a spec 1.4 secret
	// pattern. It is empty for an in-scope path that is not a secret.
	Rule string
	// Secret is true when the path matches a secret pattern, also when
	// the user opted in and the path is in scope.
	Secret bool
}

// Scope decides which paths of one workspace are in scope.
type Scope struct{}

// NewScope returns the engine for a workspace.
func NewScope(fsys fs.FS, exclude []string, protectSecrets bool) (*Scope, error) {
	return &Scope{}, nil
}

// Decide returns the decision for rel.
func (s *Scope) Decide(rel string, isDir bool) Decision {
	return Decision{}
}
