package secret

import (
	"bytes"
	"crypto/rand"
	"strings"
	"testing"
)

func TestNewIsWellFormedForItsOwnPrefixOnly(t *testing.T) {
	first, err := New(rand.Reader, "kind_a_")
	if err != nil {
		t.Fatal(err)
	}
	second, _ := New(rand.Reader, "kind_a_")
	if first == second {
		t.Fatal("two secrets are equal")
	}
	if !WellFormed("kind_a_", first) || WellFormed("kind_b_", first) {
		t.Fatalf("%q is recognised as the wrong kind", first)
	}
	if hashed := Hash(first); len(hashed) != 64 || strings.Contains(hashed, first) || hashed == Hash(second) {
		t.Fatalf("hash = %q", hashed)
	}
	if Hint(first) != first[len(first)-4:] {
		t.Fatalf("hint = %q", Hint(first))
	}
}

func TestWellFormedRefusesOtherShapes(t *testing.T) {
	for _, bad := range []string{"", "k_", "k_short", "k_" + strings.Repeat("A", 52), "k_" + strings.Repeat("1", 52), "k_" + strings.Repeat("a", 53), strings.Repeat("a", 52)} {
		if WellFormed("k_", bad) {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestNewReportsAFailedRandomSource(t *testing.T) {
	if value, err := New(bytes.NewReader([]byte("short")), "k_"); err == nil || value != "" {
		t.Fatalf("%q %v", value, err)
	}
}
