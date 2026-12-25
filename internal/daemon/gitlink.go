package daemon

import "time"

// gitlinksDir is the folder of a workspace store that holds the hard links
// to the Git object files (architecture section 4).
const gitlinksDir = "gitlinks"

// linkRetry is how often links that failed are tried again (provisional).
// A var so tests can shorten it.
var linkRetry = 30 * time.Second
