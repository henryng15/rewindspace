//go:build darwin

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	keyService = "rws-s8-throwaway"
	keyAccount = "probe"
)

// security runs /usr/bin/security with a time limit: a GUI prompt would
// show up as a hang on a runner.
func security(stdin string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "/usr/bin/security", args...)
	c.Stdin = strings.NewReader(stdin)
	t := time.Now()
	b, err := c.CombinedOutput()
	s := strings.TrimSpace(string(b))
	if ctx.Err() != nil {
		s = "HUNG (waiting for a prompt?)"
	} else if err != nil {
		s += " [" + err.Error() + "]"
	}
	if s == "" {
		s = "ok"
	}
	return fmt.Sprintf("%s (%v)", strings.ReplaceAll(s, "\n", "; "), time.Since(t).Round(time.Millisecond))
}

func keychain(dir string) {
	kc := dir + "/s8.keychain-db"
	say("default keychain of the runner: %s", strings.ReplaceAll(security("", "default-keychain"), os.Getenv("HOME"), "$HOME"))
	say("create-keychain: %s", security("", "create-keychain", "-p", "throwaway", kc))
	defer func() { say("delete-keychain: %s", security("", "delete-keychain", kc)) }()
	say("unlock-keychain: %s", security("", "unlock-keychain", "-p", "throwaway", kc))
	// go-keyring feeds add-generic-password to `security -i` on stdin.
	cmd := fmt.Sprintf("add-generic-password -U -s %s -a %s -w not-a-secret %s\n", keyService, keyAccount, kc)
	say("add item through security -i: %s", security(cmd, "-i"))
	say("find item: %s", security("", "find-generic-password", "-s", keyService, "-a", keyAccount, "-w", kc))

	// A different, changed binary reads the item through security.
	exe, err := os.Executable()
	must(err)
	src, err := os.Open(exe)
	must(err)
	defer src.Close()
	other := dir + "/changed-binary"
	dst, err := os.OpenFile(other, os.O_WRONLY|os.O_CREATE, 0o755)
	must(err)
	_, err = io.Copy(dst, src)
	must(err)
	must(dst.Close())
	say("re-sign the copy under another identity: %s", out("codesign", "--force", "--sign", "-", "--identifier", "rws.s8.other", other))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, other, "-sub", "keyread", kc).CombinedOutput()
	say("changed binary reads it through security: %q (%s, hung %v)", strings.TrimSpace(string(b)), en(err), ctx.Err() != nil)
	say("access list of the item: %s", security("", "dump-keychain", "-a", kc))

	say("lock-keychain: %s", security("", "lock-keychain", kc))
	say("find with the keychain locked: %s", security("", "find-generic-password", "-s", keyService, "-a", keyAccount, "-w", kc))
	say("unlock again: %s", security("", "unlock-keychain", "-p", "throwaway", kc))
	say("delete item: %s", security("", "delete-generic-password", "-s", keyService, "-a", keyAccount, kc))
}
