package size_test

import (
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/host/size"
)

func TestMostRecentlyUsedWins(t *testing.T) {
	a := size.New(size.Size{Cols: 80, Rows: 24})
	a.Attach("laptop", size.Size{Cols: 200, Rows: 50})
	a.Attach("phone", size.Size{Cols: 40, Rows: 30}) // no one active: last attached wins
	if got := a.Current(); got != (size.Size{Cols: 40, Rows: 30}) {
		t.Fatalf("got %v", got)
	}
	a.Active("laptop")
	if got := a.Current(); got != (size.Size{Cols: 200, Rows: 50}) {
		t.Fatalf("after laptop typed: %v", got)
	}
	if _, changed := a.Resize("phone", size.Size{Cols: 41, Rows: 30}); changed {
		t.Fatal("a resize from the other device changed the PTY")
	}
	a.Detach("laptop")
	if got := a.Current(); got != (size.Size{Cols: 41, Rows: 30}) {
		t.Fatalf("after laptop left: %v", got)
	}
	a.Detach("phone")
	if got := a.Current(); got != (size.Size{Cols: 41, Rows: 30}) {
		t.Fatalf("with nobody attached the size must stay: %v", got)
	}
}

func TestClamped(t *testing.T) {
	a := size.New(size.Size{})
	if got := a.Current(); got != (size.Size{Cols: 2, Rows: 2}) {
		t.Fatalf("initial %v", got)
	}
	a.Attach("x", size.Size{Cols: 5000, Rows: 9000})
	if got := a.Current(); got != (size.Size{Cols: 1000, Rows: 500}) {
		t.Fatalf("got %v", got)
	}
}
