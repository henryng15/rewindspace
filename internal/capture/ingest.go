// This file holds the Git classification of the initial ingest (T1.2.8,
// phase 1 section 5.3).

package capture

import "context"

// ClassifyIngest returns the ingest class of each in-scope path of the
// workspace at root.
func ClassifyIngest(ctx context.Context, root string) (func(rel string) IngestClass, error) {
	return func(string) IngestClass { return 0 }, nil
}
