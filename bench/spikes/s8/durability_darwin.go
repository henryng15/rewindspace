//go:build darwin

package main

import (
	"database/sql"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

func fcntl(fd, cmd int) error {
	_, err := unix.FcntlInt(uintptr(fd), cmd, 0)
	return err
}

var syncs = []struct {
	name string
	sync func(*os.File) error
}{
	{"fsync", func(f *os.File) error { return unix.Fsync(int(f.Fd())) }},
	{"F_BARRIERFSYNC", func(f *os.File) error { return fcntl(int(f.Fd()), unix.F_BARRIERFSYNC) }},
	{"F_FULLFSYNC", func(f *os.File) error { return fcntl(int(f.Fd()), unix.F_FULLFSYNC) }},
	{"os.File.Sync", (*os.File).Sync},
}

func durability(dir string) {
	buf := make([]byte, 4096)
	f, err := os.Create(dir + "/data")
	must(err)
	defer f.Close()
	for _, s := range syncs {
		var d []time.Duration
		var last error
		for end := time.Now().Add(6 * time.Second); len(d) < 500 && time.Now().Before(end); {
			_, err := f.Write(buf)
			must(err)
			t := time.Now()
			if err := s.sync(f); err != nil {
				last = err
			}
			d = append(d, time.Since(t))
		}
		lat(fmt.Sprintf("4 KiB write + %s (%s)", s.name, en(last)), d)
	}

	dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	must(err)
	defer unix.Close(dfd)
	for _, s := range []struct {
		name string
		sync func() error
	}{
		{"fsync", func() error { return unix.Fsync(dfd) }},
		{"F_BARRIERFSYNC", func() error { return fcntl(dfd, unix.F_BARRIERFSYNC) }},
		{"F_FULLFSYNC", func() error { return fcntl(dfd, unix.F_FULLFSYNC) }},
	} {
		var d []time.Duration
		var last error
		for i := range 100 {
			must(os.WriteFile(fmt.Sprintf("%s/n%s%d", dir, s.name, i), nil, 0o600))
			t := time.Now()
			if err := s.sync(); err != nil {
				last = err
			}
			d = append(d, time.Since(t))
		}
		lat(fmt.Sprintf("directory %s after a create (%s)", s.name, en(last)), d)
	}

	batch(dir)
	sqlite(dir)
}

// batch compares ways to make 1000 small new files durable, which the
// Linux restore does with one syncfs.
func batch(dir string) {
	const n = 1000
	round := 0
	run := func(name string, per func(*os.File) error, last func(dirFD int) error) {
		round++
		d := fmt.Sprintf("%s/batch%d", dir, round)
		must(os.Mkdir(d, 0o755))
		unix.Sync()
		time.Sleep(time.Second)
		buf := make([]byte, 4096)
		start := time.Now()
		var failed error
		for i := range n {
			f, err := os.Create(fmt.Sprintf("%s/%d", d, i))
			must(err)
			_, err = f.Write(buf)
			must(err)
			if per != nil {
				if err := per(f); err != nil {
					failed = err
				}
			}
			must(f.Close())
		}
		wrote := time.Since(start)
		dfd, err := unix.Open(d, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		must(err)
		defer unix.Close(dfd)
		t := time.Now()
		if last != nil {
			if err := last(dfd); err != nil {
				failed = err
			}
		}
		say("%d files, %s: write loop %v, final step %v, total %v (%s)", n, name, wrote.Round(time.Millisecond), time.Since(t).Round(time.Microsecond), time.Since(start).Round(time.Millisecond), en(failed))
	}
	fs := func(f *os.File) error { return unix.Fsync(int(f.Fd())) }
	bar := func(f *os.File) error { return fcntl(int(f.Fd()), unix.F_BARRIERFSYNC) }
	full := func(dfd int) error { return fcntl(dfd, unix.F_FULLFSYNC) }
	vol := func(flags uintptr) func(int) error {
		return func(dfd int) error { _, err := call(fsyncVolumeAddr, uintptr(dfd), flags, 0); return err }
	}
	run("no sync", nil, nil)
	run("sync(2) only", nil, func(int) error { unix.Sync(); return nil })
	run("fsync_volume_np(WAIT)", nil, vol(2))
	run("fsync_volume_np(WAIT|FULLSYNC)", nil, vol(3))
	run("fsync each + F_FULLFSYNC on the dir", fs, full)
	run("F_BARRIERFSYNC each + F_FULLFSYNC on the dir", bar, full)
	run("os.File.Sync each", (*os.File).Sync, full)
}

func sqlite(dir string) {
	for i, pragmas := range []string{
		"_pragma=synchronous(FULL)",
		"_pragma=synchronous(FULL)&_pragma=fullfsync(1)",
		"_pragma=synchronous(FULL)&_pragma=checkpoint_fullfsync(1)",
	} {
		db, err := sql.Open("sqlite", fmt.Sprintf("file:%s/db%d?_pragma=journal_mode(WAL)&%s", dir, i, pragmas))
		must(err)
		db.SetMaxOpenConns(1)
		var version string
		var full, ck int
		must(db.QueryRow("select sqlite_version()").Scan(&version))
		must(db.QueryRow("pragma fullfsync").Scan(&full))
		must(db.QueryRow("pragma checkpoint_fullfsync").Scan(&ck))
		_, err = db.Exec("create table t(x blob)")
		must(err)
		var d []time.Duration
		for end := time.Now().Add(6 * time.Second); len(d) < 500 && time.Now().Before(end); {
			t := time.Now()
			_, err := db.Exec("insert into t values (randomblob(100))")
			must(err)
			d = append(d, time.Since(t))
		}
		lat(fmt.Sprintf("SQLite %s WAL %s (reads back fullfsync=%d checkpoint_fullfsync=%d) commit", version, pragmas, full, ck), d)
		var c []time.Duration
		for range 20 {
			_, err := db.Exec("insert into t values (randomblob(100000))")
			must(err)
			t := time.Now()
			_, err = db.Exec("pragma wal_checkpoint(TRUNCATE)")
			must(err)
			c = append(c, time.Since(t))
		}
		lat("  checkpoint(TRUNCATE) of about 100 KB", c)
		must(db.Close())
	}
}
