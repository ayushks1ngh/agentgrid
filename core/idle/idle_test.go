package idle

import (
	"context"
	"testing"
	"time"
)

func waited(p *Pacer, every time.Duration) time.Duration {
	start := time.Now()
	p.Wait(context.Background(), every)
	return time.Since(start)
}

func TestALoopLooksOftenWhileThingsHappenAndRarelyWhenTheyDoNot(t *testing.T) {
	p := New(400*time.Millisecond, 50*time.Millisecond)
	if d := waited(p, 5*time.Millisecond); d > 200*time.Millisecond {
		t.Fatalf("just started, yet it waited %s", d)
	}
	time.Sleep(60 * time.Millisecond)
	if d := waited(p, 5*time.Millisecond); d < 300*time.Millisecond {
		t.Fatalf("quiet, yet it looked again after %s", d)
	}
}

func TestSomethingHappeningWakesEveryLoop(t *testing.T) {
	p := New(time.Hour, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	done := make(chan bool, 3)
	for range 3 {
		go func() { done <- p.Wait(context.Background(), time.Millisecond) }()
	}
	time.Sleep(50 * time.Millisecond)
	p.mu.Lock()
	p.quiet = time.Hour // stay awake from here, however slow the machine is
	p.mu.Unlock()
	p.Touch()
	for range 3 {
		select {
		case ok := <-done:
			if !ok {
				t.Fatal("told to stop")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a loop slept through it")
		}
	}
}

func TestWaitEndsWithItsContextAndANilPacerKeepsTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := New(time.Hour, 0)
	if p.Wait(ctx, time.Hour) {
		t.Fatal("the context has ended")
	}
	var none *Pacer
	none.Touch()
	if d := waited(none, 5*time.Millisecond); d < 5*time.Millisecond {
		t.Fatalf("returned after %s", d)
	}
}

// A rest shorter than a loop's own interval must not make it look more often.
func TestRestNeverSpeedsALoopUp(t *testing.T) {
	p := New(time.Millisecond, 0)
	if d := waited(p, 50*time.Millisecond); d < 50*time.Millisecond {
		t.Fatalf("looked again after %s", d)
	}
}
