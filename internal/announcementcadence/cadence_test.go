package announcementcadence

import "testing"

func TestCadenceAndRepeatedGeneration(t *testing.T) {
	var c Counter
	for n := uint64(1); n <= 7; n++ {
		id := Transition{Epoch: 1, Sequence: n}
		want := (n-1)%3 == 0
		for i := 0; i < 3; i++ {
			if got, ok := c.Preview(id); !ok || got != want {
				t.Fatalf("preview %d: %v %v", n, got, ok)
			}
		}
		for i := 0; i < 2; i++ {
			if got, ok := c.Commit(id); !ok || got != want {
				t.Fatalf("commit %d: %v %v", n, got, ok)
			}
		}
	}
}

func TestSupersededPreviewDoesNotCount(t *testing.T) {
	var c Counter
	c.Preview(Transition{1, 1}) // abandoned synthesis is not a transition
	if got, ok := c.Commit(Transition{1, 2}); !ok || !got {
		t.Fatal("first committed transition should be selected")
	}
	if _, ok := c.Commit(Transition{1, 1}); ok {
		t.Fatal("stale sequence accepted")
	}
	if got, ok := c.Commit(Transition{2, 1}); !ok || got {
		t.Fatal("new epoch should continue session cadence")
	}
	if _, ok := c.Commit(Transition{1, 3}); ok {
		t.Fatal("stale epoch accepted")
	}
	if _, ok := c.Commit(Transition{}); ok {
		t.Fatal("zero identity accepted")
	}
}
