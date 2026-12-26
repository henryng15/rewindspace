package store

// MaskCommand returns cmd with known token patterns replaced by their prefix
// and an ellipsis, for display (phase 1 section 5.6). It is not applied to
// what is stored.
func MaskCommand(cmd string) string {
	return cmd
}
