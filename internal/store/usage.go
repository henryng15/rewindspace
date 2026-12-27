package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Reads for the Protection Report and the storage view (T1.5.9). Each is
// one query; none takes the store lock.

// ObjectBytes are the pack record bytes of the stored objects, by kind.
type ObjectBytes struct {
	Content, Chunk, Manifest int64
}

// PathUsage is the history size of one path: the record bytes of the
// objects its versions name, each counted once for the path, the chunks
// of a manifest included.
type PathUsage struct {
	Path     string
	Bytes    int64
	Versions int64
}

// LastVersionMS returns the capture time of the newest versions row (the
// highest id), 0 when there is none.
func (m *Meta) LastVersionMS(ctx context.Context) (int64, error) {
	return m.count(ctx, `SELECT coalesce((SELECT captured_at_ms FROM versions ORDER BY id DESC LIMIT 1), 0)`)
}

// GapsSince returns the gaps open now or ended at or after sinceMS, newest
// start first, at most limit of them, and how many there are.
func (m *Meta) GapsSince(ctx context.Context, sinceMS int64, limit int) ([]Gap, int64, error) {
	n, err := m.RecentGaps(ctx, sinceMS)
	if err != nil {
		return nil, 0, err
	}
	rows, err := m.db.QueryContext(ctx, `SELECT id, from_ms, to_ms, scope, reason FROM gaps
		WHERE to_ms IS NULL OR to_ms >= ? ORDER BY from_ms DESC, id DESC LIMIT ?`, sinceMS, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("read gaps: %w", err)
	}
	defer rows.Close()
	out := []Gap{}
	for rows.Next() {
		var g Gap
		var to sql.NullInt64
		var scope sql.NullString
		if err := rows.Scan(&g.ID, &g.FromMS, &to, &scope, &g.Reason); err != nil {
			return nil, 0, fmt.Errorf("read gaps: %w", err)
		}
		g.ToMS, g.Scope = to.Int64, scope.String
		out = append(out, g)
	}
	return out, n, rows.Err()
}

// ObjectBytes sums the record bytes of the objects stored in a pack, by
// kind. Their sum is that of packs.live_bytes.
func (m *Meta) ObjectBytes(ctx context.Context) (ObjectBytes, error) {
	var ob ObjectBytes
	rows, err := m.db.QueryContext(ctx, `SELECT kind, sum(stored_len + ?) FROM objects
		WHERE pack_id IS NOT NULL GROUP BY kind`, RecordHeaderSize+RecordTagSize)
	if err != nil {
		return ob, fmt.Errorf("object bytes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, n int64
		if err := rows.Scan(&kind, &n); err != nil {
			return ob, fmt.Errorf("object bytes: %w", err)
		}
		switch kind {
		case objectKindBlob:
			ob.Content += n
		case objectKindManifest:
			ob.Manifest += n
		case objectKindChunk:
			ob.Chunk += n
		}
	}
	return ob, rows.Err()
}

// topPathsQuery sizes the history of every path: the distinct objects its
// versions name and the chunks of those that are manifests, each pair of
// path and object once. It reads every versions row.
const topPathsQuery = `WITH vo AS (SELECT DISTINCT path_id, object_id FROM versions WHERE object_id IS NOT NULL),
parts AS (
	SELECT path_id, object_id AS id FROM vo
	UNION
	SELECT vo.path_id, c.chunk_id FROM vo JOIN chunks c ON c.object_id = vo.object_id
),
sized AS (
	SELECT parts.path_id, sum(o.stored_len + ?1) AS bytes FROM parts JOIN objects o ON o.id = parts.id
	WHERE o.pack_id IS NOT NULL GROUP BY parts.path_id
),
best AS (
	SELECT s.path_id, s.bytes, p.rel_path FROM sized s JOIN paths p ON p.id = s.path_id
	ORDER BY s.bytes DESC, p.rel_path LIMIT ?2
)
SELECT rel_path, bytes, (SELECT count(*) FROM versions v WHERE v.path_id = best.path_id) FROM best
ORDER BY bytes DESC, rel_path`

// TopPaths returns the limit paths with the largest history, largest
// first. An object two paths share counts for both.
func (m *Meta) TopPaths(ctx context.Context, limit int) ([]PathUsage, error) {
	rows, err := m.db.QueryContext(ctx, topPathsQuery, RecordHeaderSize+RecordTagSize, limit)
	if err != nil {
		return nil, fmt.Errorf("top paths: %w", err)
	}
	defer rows.Close()
	out := []PathUsage{}
	for rows.Next() {
		var u PathUsage
		if err := rows.Scan(&u.Path, &u.Bytes, &u.Versions); err != nil {
			return nil, fmt.Errorf("top paths: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
