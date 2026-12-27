//go:build failpoint

package failpoint

import (
	"errors"
	"testing"
)

func TestSetErrorFiresOnItsHit(t *testing.T) {
	t.Cleanup(Reset)
	if err := Set("a", Error, 2); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{false, true, false} {
		err := Inject("a")
		if got := errors.Is(err, ErrInjected); got != want {
			t.Fatalf("call %d: %v, want injected %v", i+1, err, want)
		}
	}
	if err := Inject("b"); err != nil {
		t.Fatalf("unarmed failpoint: %v", err)
	}
	if h := Hits(); h["a"] != 3 || h["b"] != 1 {
		t.Fatalf("Hits() = %v, want a 3, b 1", h)
	}
	Reset()
	if err := Inject("a"); err != nil || Hits()["a"] != 1 {
		t.Fatalf("after Reset: %v, hits %v", err, Hits())
	}
}

func TestSetRejectsBadArguments(t *testing.T) {
	t.Cleanup(Reset)
	if err := Set("a", "explode", 1); err == nil {
		t.Error("unknown action accepted")
	}
	if err := Set("a", Crash, 0); err == nil {
		t.Error("hit 0 accepted")
	}
}

func TestAlsoKeepsArmed(t *testing.T) {
	t.Cleanup(Reset)
	if err := Set("a", Error, 1); err != nil {
		t.Fatal(err)
	}
	if err := Inject("b"); err != nil {
		t.Fatal(err)
	}
	if err := Also("b", Error, 1); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(Inject("a"), ErrInjected) || !errors.Is(Inject("b"), ErrInjected) || Inject("b") != nil {
		t.Fatal("want a and b to fail once each")
	}
}
