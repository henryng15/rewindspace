// Command s3 is the Phase 0 spike S3: commit throughput of modernc.org/sqlite
// with journal_mode=WAL and synchronous=FULL on the local filesystem, at
// several batch sizes, with and without a pack fsync before each commit.
// See docs/spikes/S3.md.
package main

import (
	"bufio"
	"crypto/rand"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE objects(object_id BLOB PRIMARY KEY, pack INTEGER NOT NULL, off INTEGER NOT NULL, len INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE versions(id INTEGER PRIMARY KEY, path_id INTEGER NOT NULL, object_id BLOB NOT NULL, size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL);
CREATE INDEX versions_path ON versions(path_id, id);`

type result struct {
	commitsPerSec, rowsPerSec float64
	p50, p99                  time.Duration
}

func main() {
	parent := flag.String("dir", os.TempDir(), "parent of the temp data directory")
	runs := flag.Int("runs", 5, "runs per configuration")
	per := flag.Duration("per", 2*time.Second, "time per configuration and run")
	flag.Parse()

	tmp, err := os.MkdirTemp(*parent, "rws-s3-")
	check(err)
	defer os.RemoveAll(tmp)
	go watchdog(tmp)

	batches := []int{1, 10, 100, 256, 1000} // 256 is the Phase 1 design value
	modes := []string{"sqlite", "pack+sqlite"}
	res := map[string][]result{}
	for r := 0; r < *runs; r++ { // interleave runs so drift spreads over all configurations
		for _, m := range modes {
			for _, b := range batches {
				res[key(m, b)] = append(res[key(m, b)], runOne(tmp, m, b, *per))
			}
		}
	}

	fmt.Printf("dir=%s fs=%s runs=%d per=%s\n", tmp, fsType(tmp), *runs, *per)
	fmt.Println("| mode | batch | commits/s median | commits/s min-max | rows/s median | commit p50 ms | commit p99 ms |")
	fmt.Println("|---|---|---|---|---|---|---|")
	for _, m := range modes {
		for _, b := range batches {
			rs := res[key(m, b)]
			c := pick(rs, func(x result) float64 { return x.commitsPerSec })
			rw := pick(rs, func(x result) float64 { return x.rowsPerSec })
			p50 := pick(rs, func(x result) float64 { return ms(x.p50) })
			p99 := pick(rs, func(x result) float64 { return ms(x.p99) })
			fmt.Printf("| %s | %d | %.0f | %.0f-%.0f | %.0f | %.2f | %.2f |\n",
				m, b, median(c), c[0], c[len(c)-1], median(rw), median(p50), median(p99))
		}
	}
	fmt.Printf("VmHWM=%s VmRSS=%s\n", procStatus("VmHWM"), procStatus("VmRSS"))
}

func runOne(tmp, mode string, batch int, per time.Duration) result {
	dir, err := os.MkdirTemp(tmp, "run-")
	check(err)
	defer os.RemoveAll(dir)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "journal.db")+
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)")
	check(err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	var jm string
	var sync int
	check(db.QueryRow("PRAGMA journal_mode").Scan(&jm))
	check(db.QueryRow("PRAGMA synchronous").Scan(&sync))
	if jm != "wal" || sync != 2 {
		panic(fmt.Sprintf("pragmas not applied: journal_mode=%s synchronous=%d", jm, sync))
	}
	_, err = db.Exec(schema)
	check(err)

	var pack *os.File
	if mode == "pack+sqlite" {
		pack, err = os.OpenFile(filepath.Join(dir, "pack-0001"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		check(err)
		defer pack.Close()
	}
	record := make([]byte, 4096)
	ids := make([]byte, 32*batch)
	var lat []time.Duration
	rows, off := 0, 0
	start := time.Now()
	for time.Since(start) < per || len(lat) < 20 {
		_, err := rand.Read(ids)
		check(err)
		t0 := time.Now()
		if pack != nil { // the spec 3 order: pack bytes durable before the metadata commit
			for i := 0; i < batch; i++ {
				_, err := pack.Write(record)
				check(err)
			}
			check(pack.Sync())
		}
		tx, err := db.Begin()
		check(err)
		insObj, err := tx.Prepare("INSERT INTO objects(object_id, pack, off, len) VALUES(?, 1, ?, 4096)")
		check(err)
		insVer, err := tx.Prepare("INSERT INTO versions(path_id, object_id, size, mtime_ns) VALUES(?, ?, 4096, ?)")
		check(err)
		for i := 0; i < batch; i++ {
			id := ids[32*i : 32*i+32]
			_, err = insObj.Exec(id, off)
			check(err)
			_, err = insVer.Exec(rows%100000, id, t0.UnixNano())
			check(err)
			off += 4096
			rows++
		}
		check(insObj.Close())
		check(insVer.Close())
		check(tx.Commit())
		lat = append(lat, time.Since(t0))
	}
	el := time.Since(start).Seconds()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	return result{
		commitsPerSec: float64(len(lat)) / el,
		rowsPerSec:    float64(rows) / el,
		p50:           lat[len(lat)/2],
		p99:           lat[(len(lat)*99)/100],
	}
}

func key(m string, b int) string { return m + "/" + strconv.Itoa(b) }
func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func pick(rs []result, f func(result) float64) []float64 {
	v := make([]float64, len(rs))
	for i, r := range rs {
		v[i] = f(r)
	}
	sort.Float64s(v)
	return v
}

func median(v []float64) float64 {
	if len(v)%2 == 1 {
		return v[len(v)/2]
	}
	return (v[len(v)/2-1] + v[len(v)/2]) / 2
}

func fsType(p string) string {
	out, _ := os.ReadFile("/proc/self/mountinfo")
	best, typ := "", "?"
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		for i, x := range f {
			if x == "-" && i+1 < len(f) && len(f) > 4 {
				if strings.HasPrefix(p, f[4]) && len(f[4]) > len(best) {
					best, typ = f[4], f[i+1]
				}
			}
		}
	}
	return typ
}

func procStatus(field string) string {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return "?"
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if strings.HasPrefix(s.Text(), field+":") {
			return strings.Join(strings.Fields(s.Text())[1:], " ")
		}
	}
	return "?"
}

// watchdog stops the run when MemAvailable drops below 400 MiB
// (docs/03-engineering-standards.md section 3.1).
func watchdog(tmp string) {
	for range time.Tick(200 * time.Millisecond) {
		b, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemAvailable:" {
				if kb, _ := strconv.Atoi(f[1]); kb < 400*1024 {
					fmt.Fprintln(os.Stderr, "watchdog: MemAvailable below 400 MiB, stopping")
					os.RemoveAll(tmp)
					os.Exit(3)
				}
			}
		}
	}
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}
