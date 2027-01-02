package daemon

import "time"

// listTimeout is how long a listing of a root may take before the folder
// counts as denied: macOS holds the open while it asks the user. A var so
// tests can shorten it.
var listTimeout = 5 * time.Second
